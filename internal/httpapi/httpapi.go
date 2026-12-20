// Package httpapi is the HTTP control surface: the httpwire API (dumps.run,
// behind the AUTH_TOKEN bearer, and the API's document and reference under
// /api, with its catalog at /.well-known/api-catalog), GET /healthz,
// GET /readyz and GET /metrics. It owns no domain logic; the
// dump run is driven through a Trigger that both the handler and the optional
// built-in ticker share, so single-flight lives in exactly one place.
package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/docs"
	"github.com/cplieger/pg-autodump/internal/dump"
)

// readHeaderTimeout guards against slow-header (slowloris) clients. There is no
// write timeout: a dump run holds the response open for minutes by design.
const readHeaderTimeout = 10 * time.Second

// Trigger runs one dump under the in-process single-flight guard and the
// cross-process cycle lock (scheduler.Exclusive). The run context is derived
// from context.Background(), not the HTTP request, so a client disconnect
// never cancels the dump — only shutdown does, via the guard. The cycle lock
// extends single-flight across processes: an exec'd `pg-autodump run` can
// never dump concurrently with the server, and a rerun it queues mid-cycle is
// executed by the server before Run returns (depth-1 coalescing).
type Trigger struct {
	guard *dump.Guard
	cycle *scheduler.Exclusive
	orch  *dump.Orchestrator
	log   *slog.Logger
}

// NewTrigger builds a Trigger.
func NewTrigger(guard *dump.Guard, cycle *scheduler.Exclusive, orch *dump.Orchestrator, log *slog.Logger) *Trigger {
	if log == nil {
		log = slog.Default()
	}
	return &Trigger{guard: guard, cycle: cycle, orch: orch, log: log}
}

// Run executes one dump run if none is in flight. OutcomeRan or
// OutcomeRanQueued carries the caller's own run's results; rerun demand that
// exec'd runs queue meanwhile is consumed before Run returns. OutcomeSkipped
// means a run is in progress here or in an exec'd `pg-autodump run`, and
// OutcomeGated that shutdown was signalled first. A non-nil error means the
// cross-process cycle coordination failed and nothing ran.
func (t *Trigger) Run() ([]dump.Result, scheduler.Outcome, error) {
	runCtx, cancel := context.WithCancel(context.Background())
	release, acquired := t.guard.TryAcquire(cancel)
	if !acquired {
		cancel()
		return nil, scheduler.OutcomeSkipped, nil
	}
	defer release()
	defer cancel()

	var out []dump.Result
	got := false
	outcome, exErr := t.cycle.RunOrSkip(func() error {
		r := t.orch.Run(runCtx)
		if !got {
			out, got = r, true
		}
		return nil
	})
	if !got {
		if exErr != nil && outcome != scheduler.OutcomeNone {
			// An error beside OutcomeSkipped or OutcomeGated comes from the
			// counter file: the outcome still says why nothing ran.
			t.log.Warn("cycle coordination error; nothing ran", "outcome", outcome.String(), "err", exErr)
			return nil, outcome, nil
		}
		return nil, outcome, exErr
	}
	if exErr != nil {
		// The run completed; a queue-file error only degrades rerun
		// coalescing, so it is logged rather than failing the caller's run.
		t.log.Warn("cycle coordination error after run", "err", exErr)
	}
	return out, outcome, nil
}

// Deps are the wiring NewServer needs.
type Deps struct {
	Trigger *Trigger
	Log     *slog.Logger
	// Healthz serves GET /healthz.
	Healthz http.Handler
	// Readyz serves GET /readyz.
	Readyz http.Handler
	// Metrics serves GET /metrics.
	Metrics http.Handler
	// AuthToken is the bearer dumps.run admits; the zero Secret admits no
	// request.
	AuthToken masked.Secret
	// AllowedHosts is the ALLOWED_HOSTS value, unparsed. NewServer parses it
	// into the listener's Host policy once the API exists, so a refused Host
	// answers through the listener's responder.
	AllowedHosts string
}

// NewServer wires the routes and returns a configured *http.Server. It fails
// when the API table and its bindings do not build an API.
func NewServer(d *Deps) (*http.Server, error) {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	api, err := newAPI(d, log)
	if err != nil {
		return nil, err
	}
	// Every writer in front of the API refuses through its responder, so a
	// refusal of a path the API claims carries its Wire-Version and any other
	// refusal carries none.
	errs := api.Responder()
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", d.Healthz)
	mux.Handle("GET /readyz", d.Readyz)
	mux.Handle("GET /metrics", d.Metrics)
	// The API is mounted at what it claims: its prefix, every path under it
	// and its catalog.
	mux.Handle(prefix, api)
	mux.Handle(prefix+"/", api)
	mux.Handle(httpwire.APICatalogPath, api)
	// Every other path, and a probe path under a method other than GET or
	// HEAD, is no route's: the not_found envelope, so no request gets a
	// ServeMux redirect or plain-text answer.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		errs(w, r, http.StatusNotFound, httpwire.CodeNotFound, "no route matches the path")
	})

	// Outermost first: the auth-failure throttle sits outside Logging so a
	// bad-bearer flood gets 429s without an access line each, and
	// SecurityHeaders sits inside Recoverer so its baseline survives onto a
	// recovered 500. client_ip is the bare socket peer: no proxy fronts this sidecar.
	handler := httpserver.Chain(mux,
		authFailureLimiter(d.AuthToken, errs),
		httpserver.Logging(httpserver.WithLogger(log), httpserver.WithProbeLogLevel("/healthz", "/readyz", "/metrics"), httpserver.WithClientIP()),
		httpserver.Recoverer(httpserver.WithRecoverLogger(log), httpserver.WithRecoverResponder(errs)),
		httpserver.SecurityHeaders(),
		allowedHosts(d.AllowedHosts, log, errs).Middleware(),
		// Inside the Host policy, so a refused Host is refused as a Host (403)
		// and not as a non-canonical path.
		httpserver.CanonicalPaths(errs),
	)

	srv := httpserver.New(handler)
	srv.ReadHeaderTimeout = readHeaderTimeout
	srv.ReadTimeout = readHeaderTimeout
	srv.IdleTimeout = 60 * time.Second
	return srv, nil
}

// The token's request rate, the failed-token throttle's own (burst 10, one
// per 6 s): a scheduler sends one request per single-flight run, so only a
// runaway client or a leaked token meets it. MaxKeys is KeyedRate's floor;
// the one key is tokenPrincipal.
const (
	keyRateBurst    = 10
	keyRateInterval = 6 * time.Second
	keyRateKeys     = 16
)

func newAPI(d *Deps, log *slog.Logger) (*httpwire.API, error) {
	keyRate, err := httpserver.NewKeyedRateLimiter(httpserver.KeyedRate{Burst: keyRateBurst, Interval: keyRateInterval, MaxKeys: keyRateKeys})
	if err != nil {
		return nil, err
	}
	r := runner{trigger: d.Trigger, log: log}
	return httpwire.New(Table(), []httpwire.Binding{httpwire.Bind(rowDumpsRun, r.run)},
		httpwire.WithSchema(docs.OpenAPI),
		httpwire.WithReference(docs.Reference),
		httpwire.WithGuard(newBearerGuard(d.AuthToken)),
		httpwire.WithKeyRate(keyRate),
		httpwire.WithCursorOwner(httpwire.Principal.Credential),
		httpwire.WithLogger(log),
	)
}

type runner struct {
	trigger *Trigger
	log     *slog.Logger
}

// run runs one dump. It answers 200 and one entry per database when
// dump.CycleOK, and dump_failed otherwise, whose detail lists failed
// databases only. A request that dumps nothing is refused: a run in progress
// here or in an exec'd `pg-autodump run` is dump_in_progress, one after
// shutdown began is shutting_down, a cycle-lock failure is
// cycle_coordination_failed (the cause is logged) and a run over no databases
// is no_databases_configured.
func (r runner) run(context.Context, httpwire.Call[httpwire.None, httpwire.None, httpwire.None, httpwire.None]) (DumpRun, error) {
	results, outcome, err := r.trigger.Run()
	switch {
	case err != nil:
		r.log.Error("cycle coordination failed", "err", err)
		return DumpRun{}, &httpwire.Error{Code: codeCycleFailed, Message: "cycle coordination failed"}
	case outcome == scheduler.OutcomeGated:
		return DumpRun{}, &httpwire.Error{Code: codeShuttingDown, Message: "shutting down"}
	case outcome == scheduler.OutcomeSkipped:
		return DumpRun{}, &httpwire.Error{Code: codeInProgress, Message: "dump already in progress"}
	case len(results) == 0:
		return DumpRun{}, &httpwire.Error{Code: codeNoDatabases, Message: "no databases configured"}
	}
	if !dump.CycleOK(results) {
		f := failureOf(results)
		return DumpRun{}, &httpwire.Error{
			Code:    CodeDumpFailed,
			Message: fmt.Sprintf("%d of %d databases failed", f.Failed, f.Total),
			Detail:  f,
		}
	}
	run := DumpRun{Databases: make(DatabaseResults, len(results))}
	for i := range results {
		res := &results[i]
		run.Databases[i] = DatabaseResult{
			Host:     Name(clip(res.Host, maxName)),
			Database: Name(clip(res.DBName, maxName)),
			Outcome:  Outcome(res.Reason),
			Detail:   Detail(clip(res.Detail, maxDetail)),
			Port:     Port(res.Port),
			Bytes:    Size(res.Bytes),
		}
	}
	return run, nil
}

// failureBudget bounds the JSON of a dump_failed detail's failures, well
// under httpwire's 4 KiB detail bound, past which the answer would be
// internal_error and carry nothing.
const failureBudget = 3 << 10

// failureOf is the dump_failed detail of a cycle with a failed database.
func failureOf(results []dump.Result) DumpFailure {
	f := DumpFailure{Total: Tally(len(results))}
	used, full := 0, false
	for i := range results {
		res := &results[i]
		if res.OK() {
			continue
		}
		f.Failed++
		if full || len(f.Failures) == maxFailures {
			continue
		}
		e := FailedDatabase{Host: Name(clip(res.Host, maxName)), Database: Name(clip(res.DBName, maxName)), Outcome: Outcome(res.Reason)}
		b, err := json.Marshal(e)
		if full = err != nil || used+len(b) >= failureBudget; !full {
			used += len(b) + 1
			f.Failures = append(f.Failures, e)
		}
	}
	return f
}

// clip cuts s to at most n bytes without splitting a rune.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// authFailureLimiter throttles repeated failed bearer attempts against
// dumps.run with httpserver's FailedAuthRateLimit preset, refusing through
// errs, so the 429 carries the API's Wire-Version and the code dumps.run's
// union lists. A valid bearer is never throttled; over-budget bad-bearer
// requests get 429 before the access logger or the API, bounding the
// log-flood vector. With no token configured every attempt is a failed one,
// and the 429's message names that cause, since no credential could succeed.
func authFailureLimiter(token masked.Secret, errs httpserver.ErrorResponder) httpserver.Middleware {
	bearer := newBearerToken(token)
	when := func(r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.Path != DumpRunPath {
			return false
		}
		return !bearer.presented(r)
	}
	msg := "too many failed bearer attempts"
	if !bearer.set {
		msg = "too many refused attempts: no AUTH_TOKEN is configured, so every request is refused"
	}
	return httpserver.FailedAuthRateLimit(when, msg, httpserver.WithRateLimitResponder(errs))
}

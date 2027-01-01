// Package httpapi is the HTTP control surface: the httpwire API (dumps.run
// behind the AUTH_TOKEN bearer, and the API's description rows), GET /healthz,
// GET /readyz and GET /metrics. It owns no domain logic; the dump run is
// driven through a Trigger that both the handler and the optional built-in
// ticker share, so single-flight lives in exactly one place.
package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"time"
	"unicode/utf8"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/docs"
	"github.com/cplieger/pg-autodump/internal/dump"
)

// readHeaderTimeout guards against slow-header (slowloris) clients. There is no
// write timeout: a dump run holds the response open for minutes by design.
const readHeaderTimeout = 10 * time.Second

// Trigger runs dump cycles under the in-process single-flight guard and the
// cross-process cycle lock (scheduler.Exclusive, which owns how a rerun an
// exec'd `pg-autodump run` records is served). The run context derives from
// context.Background(), not a request, so a client disconnect never cancels
// a dump; only shutdown does, through the guard.
type Trigger struct {
	guard *dump.Guard
	cycle *scheduler.Exclusive
	orch  *dump.Orchestrator
}

// NewTrigger builds a Trigger.
func NewTrigger(guard *dump.Guard, cycle *scheduler.Exclusive, orch *dump.Orchestrator) *Trigger {
	return &Trigger{guard: guard, cycle: cycle, orch: orch}
}

// Run runs a cycle in skip mode unless this process's guard is held, which
// answers OutcomeSkipped. Its results, outcome and error are
// dump.Orchestrator.RunUnder's: an error means nothing ran.
func (t *Trigger) Run() ([]dump.Result, scheduler.Outcome, error) {
	runCtx, cancel := context.WithCancel(context.Background())
	release, acquired := t.guard.TryAcquire(cancel)
	if !acquired {
		cancel()
		return nil, scheduler.OutcomeSkipped, nil
	}
	defer release()
	defer cancel()
	return t.orch.RunUnder(runCtx, t.cycle.RunOrSkip)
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
	hosts := allowedHosts(d.AllowedHosts, log)
	failedRequests, err := failedRequestLimits(newBearerToken(d.AuthToken), hosts, errs)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", d.Healthz)
	mux.Handle("GET /readyz", d.Readyz)
	mux.Handle("GET /metrics", d.Metrics)
	// The API is mounted at what it claims: its prefix, every path under it
	// and its catalog.
	mux.Handle(prefix, api)
	mux.Handle(prefix+"/", api)
	mux.Handle(httpwire.APICatalogPath, api)
	// Unmatched paths, and probe paths under a method other than GET or HEAD,
	// get the not_found envelope instead of ServeMux's plain-text 404 or 405.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		errs(w, r, http.StatusNotFound, httpwire.CodeNotFound, "no route matches the path")
	})

	// Outermost first: the limits on failed requests sit outside Logging so a
	// flood of them gets 429s without an access line each, and Recoverer
	// sits inside Logging so the access line records a recovered 500.
	// client_ip is the bare socket peer: no proxy fronts this sidecar.
	handler := httpserver.Chain(mux,
		failedRequests,
		httpserver.Logging(httpserver.WithLogger(log), httpserver.WithProbeLogLevel("/healthz", "/readyz", "/metrics"), httpserver.WithClientIP()),
		httpserver.Recoverer(httpserver.WithRecoverLogger(log), httpserver.WithRecoverResponder(errs)),
		httpserver.SecurityHeaders(),
		hosts.Middleware(errs),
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

// The token's request rate: a scheduler sends one request per single-flight run, so only a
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

// run answers the caller's own first cycle, or a refusal when it ran none. A
// coordination failure's cause is logged here.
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

// The limits on dumps.run requests that carry no valid token. A client may
// present failedTokens wrong ones per failedTokenWindow. The requests that
// present none share one bucket.
const (
	failedTokens       = 10
	failedTokenWindow  = time.Minute
	failedTokenClients = 4096
	noTokenBurst       = 10
	noTokenInterval    = 6 * time.Second
)

func asksForDump(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == DumpRunPath
}

// failedRequestLimits holds back dumps.run requests without a valid token
// before the access log and the API, refusing through errs with the code
// dumps.run's union lists. A client past its wrong tokens waits whatever it
// presents next, the right token included, so the answer never tells whether
// a guess was right. A request that presents no token draws from a bucket of
// its own and holds back no token. So does one for a Host that hosts refuses,
// or a web page under a name of its own could use up its visitor's wrong
// tokens. With none configured every request does, and the message names that
// cause, since no credential could succeed.
func failedRequestLimits(bearer bearerToken, hosts *httpserver.HostPolicy, errs httpserver.ErrorResponder) (httpserver.Middleware, error) {
	presented := func(r *http.Request) (presented, valid bool) {
		if !bearer.set || !asksForDump(r) || !hosts.Allows(r) {
			return false, false
		}
		return bearer.check(r)
	}
	wrong, err := httpserver.NewFailureLimiter(httpserver.FailureLimits{
		PerKey: failedTokens, PerKeyWindow: failedTokenWindow, MaxKeys: failedTokenClients,
	})
	if err != nil {
		return nil, err
	}
	limitWrong := wrong.Middleware(func(r *http.Request) netip.Addr { return httpserver.ResolveClient(r).IP }, presented, errs)

	msg := "too many requests without a bearer token, or for a host name that is not allowed"
	if !bearer.set {
		msg = "too many refused attempts: no AUTH_TOKEN is configured, so every request is refused"
	}
	limitNone := httpserver.RateLimiter(noTokenBurst, noTokenInterval,
		httpserver.WithRateLimitWhen(func(r *http.Request) bool {
			given, _ := presented(r)
			return !given && asksForDump(r)
		}),
		httpserver.WithRateLimitError(httpwire.CodeTooManyAuthFailures, msg),
		httpserver.WithRateLimitResponder(errs))
	return func(next http.Handler) http.Handler { return limitWrong(limitNone(next)) }, nil
}

// Command pg-autodump is the composition root. With no argument it runs the
// HTTP server; `pg-autodump run` performs exactly one dump cycle and exits;
// `pg-autodump health` asks the server's GET /healthz for the Docker
// HEALTHCHECK (healthy iff the most recent cycle fully succeeded and, with the
// built-in timer, finished within the lease); `pg-autodump trigger` POSTs to
// the local server's /api/dumps/run. `trigger` and `run` differ on a busy
// cycle: `trigger` gets 429 (demand dropped, next tick covers it) while `run`
// queues its demand and exits 0 (the active runner owes it a cycle). Pick per
// deployment; they are not interchangeable.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/health/v2/probe"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx"
	"github.com/cplieger/pg-autodump/internal/config"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/httpapi"
	"github.com/cplieger/pg-autodump/internal/obs"
	"github.com/cplieger/pg-autodump/internal/pg"
)

// version is the release tag the image build stamps; "dev" when unstamped.
var version = "dev"

func main() { os.Exit(run(os.Args, os.LookupEnv)) }

// run dispatches the subcommand and returns a process exit code.
func run(args []string, lookupenv func(string) (string, bool)) int {
	var sub string
	if len(args) > 1 {
		sub = args[1]
	}
	switch sub {
	case "health":
		return probeHealth(os.Stderr, lookupenv, healthProbeTimeout)
	case "trigger":
		return runTrigger(os.Stdout, os.Stderr, lookupenv)
	case "run":
		return runOnce(lookupenv)
	case "", "serve":
		return runServer(lookupenv)
	default:
		// The argument is not echoed: a Compose command slot can expand a secret.
		fmt.Fprintln(os.Stderr, "invalid subcommand at argument 1; want one of: serve, run, health, trigger")
		return 2
	}
}

// healthzLease sizes the verdict's freshness deadline for GET /healthz: every
// completed cycle refreshes the verdict, so in built-in timer mode a healthy
// verdict older than two intervals plus one worst-case cycle means the ticker
// is wedged. A zero Interval (external-trigger mode) disables the lease: no
// cadence to judge.
func healthzLease(cfg *config.Config) health.Lease {
	return health.Lease{Interval: cfg.DumpInterval, Cycles: 2, Timeout: cycleRuntime(cfg), Attempts: 1}
}

// The fixed sentences GET /healthz lists; they carry no error text because the
// endpoint answers without a token.
const (
	reasonNoVerdict = "no fully successful dump cycle is on record: the last one failed, " +
		"the first after start is still running, or pg-autodump is shutting down"
	reasonTimerStopped = "no dump cycle has finished within two dump intervals plus one cycle's longest run, " +
		"so the built-in timer has stopped"
)

// healthzChecks are GET /healthz's verdict: the last cycle succeeded, and that
// healthy verdict is inside healthzLease. At most one fails at a time, so the
// reason tells a failed cycle from a stopped timer.
func healthzChecks(st *health.Status, cfg *config.Config) []health.Check {
	return []health.Check{
		{Signal: st, Reason: reasonNoVerdict},
		{Signal: st.Fresh(healthzLease(cfg).Duration()), Reason: reasonTimerStopped},
	}
}

// startupRecord is the last-run record as read at boot; the boot health
// verdict and the built-in ticker share it instead of re-reading the file.
type startupRecord struct {
	// lastRun is the ticker's LoopOptions.Last: when the last fully
	// successful cycle ended, zero for none and in external-trigger mode.
	lastRun time.Time
	last    scheduler.RunRecord
	// fresh is lastRun within one interval of boot, which skips the startup
	// dump. Always false in external-trigger mode.
	fresh bool
	known bool
}

// openRecordForWrite is the boot check that an inherited record can be
// replaced; a test substitutes a failing open.
var openRecordForWrite = func(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

// readStartupRecord reads the last-run record at boot. A record the server
// cannot rewrite would outlive every later cycle, so it is trusted only while
// a replacement can land; otherwise it reads as absent.
func readStartupRecord(path string, interval time.Duration, now time.Time, log *slog.Logger) startupRecord {
	stamp := scheduler.NewStamp(path)
	var rec startupRecord
	rec.last, rec.known = stamp.Last()
	if rec.known {
		if err := openRecordForWrite(path); err != nil {
			log.Warn("cannot rewrite the last-run record; ignoring it",
				"setting", "DUMP_DIR", "record", filepath.Base(path), "reason", dump.FSFailure(err),
				"hint", "make the record writable by the container user, or delete it")
			return startupRecord{}
		}
	}
	if interval > 0 {
		rec.lastRun = stamp.LastRun(scheduler.RetryFailed)
		rec.fresh = !rec.lastRun.IsZero() && now.Sub(rec.lastRun) < interval
	}
	return rec
}

// bootHealthy decides the verdict the server boots with. The preflight must
// pass. In built-in timer mode rec must also be fresh, so a due boot is
// unhealthy while its startup dump runs. External-trigger mode has no cadence:
// a recorded failure boots unhealthy until a cycle fully succeeds.
func bootHealthy(preErr error, interval time.Duration, rec startupRecord) bool {
	if preErr != nil {
		return false
	}
	if interval > 0 {
		return rec.fresh
	}
	return !rec.known || rec.last.OK
}

// bootHealth runs the startup preflight, reads the last-run record and records
// the boot verdict in st, returning the record the ticker shares and
// the verdict the listening line reports. A boot the record alone decided
// against gets its own Warn: in external-trigger mode no ticker speaks, and
// the failed cycle's own ERROR line is in the previous container's log.
func bootHealth(cfg *config.Config, st *health.Status, log *slog.Logger) (startupRecord, bool) {
	preErr := obs.Preflight(cfg.DumpDir, cfg.Specs)
	if preErr != nil {
		log.Error("health preconditions not met; serving but unhealthy", "err", preErr)
	}
	rec := readStartupRecord(dump.StampPath(cfg.DumpDir), cfg.DumpInterval, time.Now(), log)
	healthy := bootHealthy(preErr, cfg.DumpInterval, rec)
	if !healthy && preErr == nil {
		log.Warn("booting unhealthy: no fully successful cycle on record",
			"last_cycle", rec.last.Time, "last_cycle_ok", rec.last.OK, "record_known", rec.known,
			"hint", "health returns after the next fully successful cycle")
	}
	st.Set(healthy)
	return rec, healthy
}

// beginDrain returns the pre-drain hook httpserver.Run invokes before it drains:
// it names the shutdown cause and turns health unhealthy for good, so a cycle
// completing during the drain cannot restore healthy.
func beginDrain(ctx context.Context, st *health.Status, log *slog.Logger) func(context.Context) {
	return func(context.Context) {
		log.Info("shutting down", "cause", context.Cause(ctx))
		st.BeginDrain()
	}
}

// cycleDir holds the cross-process cycle-coordination files under /tmp; the
// server and any exec'd `pg-autodump run` share it since they run as the same
// container user.
const cycleDir = "/tmp/pg-autodump"

// cycleQueueCapacity is scheduler.Exclusive's rerun-queue depth, restated as a
// named constant because triggerTimeout bills one extra coalesced cycle per
// queue slot.
const cycleQueueCapacity = 1

// newCycleExclusive builds the cross-process cycle coordinator: at most one
// dump cycle runs at a time per container, and a `run` request arriving
// mid-cycle queues (depth cycleQueueCapacity) instead of overlapping. The gate
// stops queued reruns once shutdown is signalled; an in-flight run is never
// interrupted here — the drain path owns cancellation.
func newCycleExclusive(ctx context.Context, log *slog.Logger) (*scheduler.Exclusive, error) {
	if err := ensureCycleDir(cycleDir, log); err != nil {
		return nil, err
	}
	return scheduler.NewExclusive(cycleDir, scheduler.WithLogger(log),
		scheduler.WithGate(func() bool { return ctx.Err() == nil })), nil
}

// ensureCycleDir makes dir before scheduler.Exclusive puts the cycle lock in
// it. /tmp is shared with other principals: os.MkdirAll follows a planted
// symlink and its mode is only a request, while EnsureDataDir has the kernel
// refuse the link, refuses a folder another uid owns and sets 0700 again on a
// folder it creates. The lock is no key, so who else can reach the folder is
// the operator's setup and only warns.
func ensureCycleDir(dir string, log *slog.Logger) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return fmt.Errorf("create cycle dir parent %s: %w", filepath.Dir(dir), err)
	}
	reach, err := filesafe.EnsureDataDir(dir)
	if err != nil {
		return fmt.Errorf("create cycle dir %s: %w", dir, err)
	}
	if reach != nil {
		log.Warn("cycle.lock_folder.reach_wide", "reach", reach.String())
	}
	return nil
}

// newRegistry builds the page GET /metrics serves from the boot record. The
// cycle deadline's gap is the health lease.
func newRegistry(cfg *config.Config, rec startupRecord, start time.Time, log *slog.Logger) (*measure.Registry, *obs.Metrics) {
	return obs.NewRegistry(cfg.DumpDir, cfg.Specs, &obs.Boot{
		Last: rec.last, Known: rec.known, Start: start, Gap: healthzLease(cfg).Duration(), Version: version,
	}, log)
}

// newOrchestrator wires the dump orchestrator from validated config, shared by
// serve and run so the two entry points never drift.
func newOrchestrator(cfg *config.Config, log *slog.Logger, sink dump.HealthSink, metrics dump.Recorder) *dump.Orchestrator {
	return dump.New(&dump.Params{
		PG:          pg.New(cfg.PGPassFile),
		Logger:      log,
		Health:      sink,
		Metrics:     metrics,
		DumpDir:     cfg.DumpDir,
		Specs:       cfg.Specs,
		DumpTimeout: cfg.DumpTimeout,
		Concurrency: cfg.DumpConcurrency,
		Keep:        cfg.DumpKeep,
		FreeKBWarn:  cfg.FreeKBWarn,
	})
}

// triggerOffWarning is serve's start-time line when no token is configured.
const triggerOffWarning = "the HTTP trigger is off until AUTH_TOKEN or AUTH_TOKEN_FILE is set: " +
	"every POST " + httpapi.DumpRunPath + ", pg-autodump trigger included, is refused"

// runServer runs the serve subcommand (the default with no argument): builds
// the slog handler, loads config, sets the health verdict from the startup
// preflight and the last-run record, wires the cycle lock, dump orchestrator,
// and HTTP server, reclaims crash-orphaned temp dumps, optionally starts the
// built-in ticker, then serves until a signal and drains any in-flight dump
// within ShutdownTimeout.
func runServer(lookupenv func(string) (string, bool)) int {
	slogx.Setup(slogx.Options{})
	log := slog.Default()

	cfg, warns, err := config.Load(lookupenv)
	for _, w := range warns {
		log.Warn(string(w))
	}
	if err != nil {
		log.Error("invalid configuration; refusing to start", "err", err)
		return 1
	}
	if cfg.AuthToken.IsZero() {
		log.Warn(triggerOffWarning, "setting", "AUTH_TOKEN")
	}

	st := health.NewStatus(health.WithLogger(log))
	rec, healthy := bootHealth(&cfg, st, log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cycle, err := newCycleExclusive(ctx, log)
	if err != nil {
		log.Error("cycle coordination unavailable; refusing to start", "err", err)
		return 1
	}
	reclaimAtStartup(ctx, cfg.DumpDir, log)

	guard := &dump.Guard{}
	reg, metrics := newRegistry(&cfg, rec, time.Now(), log)
	orch := newOrchestrator(&cfg, log, st, metrics)
	trigger := httpapi.NewTrigger(guard, cycle, orch, log)
	srv, err := httpapi.NewServer(&httpapi.Deps{
		AuthToken: cfg.AuthToken,
		Hosts:     allowedHosts(cfg.AllowedHosts, log),
		Trigger:   trigger,
		Healthz:   health.CheckHandler(healthzChecks(st, &cfg)...),
		Readyz:    newReadiness(cfg.Specs, ctx.Done()),
		Metrics:   reg.Handler(),
		Log:       log,
	})
	if err != nil {
		log.Error("API table refused; refusing to start", "err", err)
		return 1
	}

	// Bind up front so a port-in-use error surfaces synchronously here rather
	// than asynchronously after serving has started.
	ln, err := httpserver.Listen(ctx, httpserver.ListenSetting{Name: "LISTEN_ADDR", Addr: cfg.ListenAddr})
	if err != nil {
		// The setting, not its value: LISTEN_ADDR may hold whatever an operator
		// pasted, and the line reaches the log. A value that bound is logged
		// below, as an address.
		log.Error("bind failed", "setting", "LISTEN_ADDR", "err", err)
		return 1
	}

	tickerDone := startTicker(ctx, rec, cfg.DumpInterval, trigger, log)

	log.Info("pg-autodump listening",
		"addr", cfg.ListenAddr, "databases", len(cfg.Specs), "concurrency", cfg.DumpConcurrency,
		"interval", cfg.DumpInterval, "boot_healthy", healthy,
		"last_cycle", rec.last.Time, "last_cycle_ok", rec.last.OK, "record_known", rec.known)

	if err := serve(ctx, stop, srv, ln, guard, tickerDone, st, cfg.ShutdownTimeout, log); err != nil {
		log.Error("server failed", "err", err)
		return 1
	}
	return 0
}

// allowedHosts is the policy of raw, the ALLOWED_HOSTS value: the listed Host
// names, plus a loopback request with a loopback Host or a request to the
// listener's own address with that address as Host, so an unset list serves
// only those. An entry no Host can match is dropped with a warning naming its
// one-based position; a set list left with no entry warns again.
func allowedHosts(raw string, log *slog.Logger) *httpserver.HostPolicy {
	policy, refused := httpserver.ParseHostSetting(httpapi.AllowedHostsSetting, httpserver.SplitHostSetting(raw),
		httpserver.WithLoopbackExempt(true), httpserver.WithHostAllowlistLogger(log),
		httpserver.WithHostResponder(httpapi.Errors))
	if len(refused.Setting) > 0 {
		log.Warn("dropping ALLOWED_HOSTS entries no Host can match; use bare host names or IPs, with no scheme, path or port-only value",
			"setting", httpapi.AllowedHostsSetting, "positions", oneBased(refused.Setting))
		if policy.Size() == 0 {
			log.Warn("ALLOWED_HOSTS has no usable entry, so every Host but the container's own is refused",
				"setting", httpapi.AllowedHostsSetting)
		}
	}
	return policy
}

// oneBased renders zero-based indexes as the one-based, comma-separated
// positions an operator counts in a list setting.
func oneBased(indexes []int) string {
	parts := make([]string, len(indexes))
	for i, n := range indexes {
		parts[i] = strconv.Itoa(n + 1)
	}
	return strings.Join(parts, ",")
}

// serve runs srv on ln until ctx ends or Serve fails on its own, then waits
// for the in-flight dump on guard and the timer goroutine (tickerDone);
// drainInFlightDump owns the budgets. stop must cancel ctx: a fatal serve
// error leaves ctx live, so serve calls stop to end the timer before waiting
// for it.
func serve(ctx context.Context, stop context.CancelFunc, srv *http.Server, ln net.Listener,
	guard *dump.Guard, tickerDone <-chan struct{}, st *health.Status, grace time.Duration, log *slog.Logger,
) error {
	// The pre-drain hook turns /healthz red before the drain begins, so a
	// prober sees the shutdown while the listener still answers.
	teardown := drainInFlightDump(guard, tickerDone, grace, log)
	return httpserver.Run(ctx, srv, ln,
		httpserver.WithTeardown(teardown),
		httpserver.WithShutdownGrace(grace),
		httpserver.WithPreDrain(beginDrain(ctx, st, log)),
		httpserver.WithServeExit(func(exitCtx context.Context) {
			stop()
			teardown(exitCtx)
		}))
}

// runOnce implements `pg-autodump run`: exactly one signal-aware dump cycle
// under the cross-process cycle lock, exiting 0 only when dump.CycleOK. When a
// cycle is already in flight the demand queues (depth cycleQueueCapacity) and
// the process exits 0 at once; results land in the active runner's log stream.
// The exit code is the run's only report: it touches no server's health. No
// listener is bound and DUMP_INTERVAL, LISTEN_ADDR and SHUTDOWN_TIMEOUT go
// unused; AUTH_TOKEN and AUTH_TOKEN_FILE are still validated, so a refused one
// exits 1 before any backup.
func runOnce(lookupenv func(string) (string, bool)) int {
	slogx.Setup(slogx.Options{})
	log := slog.Default()

	cfg, warns, err := config.Load(lookupenv)
	for _, w := range warns {
		log.Warn(string(w))
	}
	if err != nil {
		log.Error("invalid configuration; refusing to run", "err", err)
		return 1
	}
	if preErr := obs.Preflight(cfg.DumpDir, cfg.Specs); preErr != nil {
		log.Error("run preconditions not met; nothing dumped", "err", preErr)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cycle, err := newCycleExclusive(ctx, log)
	if err != nil {
		log.Error("cycle coordination unavailable", "err", err)
		return 1
	}
	orch := newOrchestrator(&cfg, log, nil, nil)

	// Capture the first execution's results as this invocation's own run; the
	// closure may run again for demand queued by OTHER processes, which
	// report through their own log lines and never change this exit code.
	var results []dump.Result
	ran := false
	outcome, exErr := cycle.Run(func() error {
		r := orch.Run(ctx)
		if !ran {
			results, ran = r, true
		}
		return nil
	})
	return exitForRun(outcome, exErr, results, ran, log)
}

// exitForRun maps a one-shot cycle's outcome to the process exit code: 0 iff
// the invocation's own run reported ok for every configured database, or its
// demand was queued/discarded behind an in-flight cycle. A gated start
// (shutdown signalled first) and a cycle infrastructure failure exit 1.
func exitForRun(outcome scheduler.Outcome, exErr error, results []dump.Result, ran bool, log *slog.Logger) int {
	switch outcome {
	case scheduler.OutcomeQueued, scheduler.OutcomeDiscarded:
		if exErr != nil {
			log.Warn("cycle coordination error after queueing; demand stands", "err", exErr)
		}
		log.Info("dump cycle already in flight; demand queued for the active runner",
			"outcome", outcome.String())
		return 0
	case scheduler.OutcomeGated:
		log.Warn("shutdown signalled before the run started; nothing dumped")
		return 1
	case scheduler.OutcomeNone, scheduler.OutcomeRan, scheduler.OutcomeRanQueued, scheduler.OutcomeSkipped:
		// OutcomeSkipped is unreachable from queue-mode Run; listed for
		// switch completeness.
	}
	if !ran {
		log.Error("cycle coordination failed; nothing ran", "err", exErr)
		return 1
	}
	if exErr != nil {
		log.Warn("cycle coordination error after run", "err", exErr)
	}
	if !dump.CycleOK(results) {
		return 1
	}
	return 0
}

// unwindBudget bounds the teardown's waits after the drain: a cancelled dump
// stopping pg_dump and removing its temp, then the timer goroutine returning.
// The scheduler's Command returns within two graces of the cancel's SIGTERM,
// so a group that outlived its SIGKILL still gets its "dump other" line.
const unwindBudget = 2*scheduler.DefaultGrace + time.Second

// drainInFlightDump returns a httpserver.Run teardown callback that waits for any
// in-flight dump to finish within the remaining drain budget and, if it does
// not, cancels it so pg_dump is killed cleanly and its staged temp removed.
// Once the dump has unwound it waits for the timer goroutine (tickerDone); a
// dump that does not unwind makes it give up without that wait. On the graceful
// path HTTP requests are already drained. On the serve-exit path the caller has
// cancelled the signal context and requests are not drained, so a request
// handler can still log after it returns.
func drainInFlightDump(guard *dump.Guard, tickerDone <-chan struct{}, grace time.Duration, log *slog.Logger) func(context.Context) {
	return func(drainCtx context.Context) {
		if !guard.WaitIdle(drainCtx) {
			log.Warn("drain budget exceeded; cancelling in-flight dump", "grace", grace)
			guard.CancelInFlight()
		}
		// A fresh budget: drainCtx may already be spent.
		unwindCtx, unwindCancel := context.WithTimeout(context.Background(), unwindBudget)
		defer unwindCancel()
		if !guard.WaitIdle(unwindCtx) {
			log.Warn("shutdown complete; in-flight dump did not unwind within the cancel budget", "grace", grace)
			return
		}
		if !httpserver.AwaitDone(unwindCtx, tickerDone) {
			log.Warn("shutdown complete; the built-in timer did not stop within the cancel budget", "grace", grace)
			return
		}
		log.Info("shutdown complete", "grace", grace)
	}
}

// reclaimAtStartup reclaims crash-orphaned temp dumps before serving, while
// briefly holding the cross-process cycle lock so a live temp from an
// already-dumping exec'd `pg-autodump run` is never reaped. A busy or
// unusable lock skips the reclaim; every dump cycle reclaims again with the
// lock held, so skipping here defers the cleanup, never leaks it.
func reclaimAtStartup(ctx context.Context, dumpDir string, log *slog.Logger) {
	lock, ok, err := scheduler.TryLock(filepath.Join(cycleDir, scheduler.ExclusiveLockName))
	if err != nil || !ok {
		return
	}
	defer lock.Unlock()
	dump.ReclaimOrphans(ctx, dumpDir, log)
}

// startTicker runs the optional built-in scheduler (DUMP_INTERVAL > 0) in its
// own goroutine until ctx ends, and returns a channel closed once it has
// returned; with the timer off the channel is already closed.
func startTicker(ctx context.Context, rec startupRecord, interval time.Duration, trigger *httpapi.Trigger, log *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	if interval <= 0 {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		runTicker(ctx, rec, interval, trigger, log)
	}()
	return done
}

// runTicker drives the built-in scheduler until ctx ends. From a 1s interval
// up (Scheduled floors below it), a fresh rec times the first dump one
// interval after the recorded cycle, so a restart neither adds a dump nor
// delays the cadence, and any other rec dumps at once. A partially failed
// cycle records failed, so every boot after one dumps at once.
func runTicker(ctx context.Context, rec startupRecord, interval time.Duration, trigger *httpapi.Trigger, log *slog.Logger) {
	startup := !rec.fresh
	if !startup {
		log.Info("startup dump skipped; the last cycle fully succeeded within one interval",
			"last_success", rec.last.Time, "interval", interval)
	}
	// A tick that passes RunLoop's ctx check as SIGTERM lands is refused by
	// the cycle gate (OutcomeGated).
	scheduler.RunLoop(ctx, func(context.Context) {
		what := "scheduled dump"
		if startup {
			what = "startup dump"
		}
		switch _, outcome, err := trigger.Run(); {
		case err != nil:
			log.Error(what+" failed; cycle coordination error", "err", err)
		case outcome == scheduler.OutcomeGated:
			log.Info(what + " skipped; shutting down")
		case outcome == scheduler.OutcomeSkipped:
			log.Warn(what + " skipped; a run is already in progress")
		case startup:
			log.Info("startup dump complete (no fully successful cycle within one interval at boot)")
		}
		startup = false
	}, scheduler.LoopOptions{
		Cadence: scheduler.Scheduled(interval),
		Last:    rec.lastRun,
	})
}

// runTrigger POSTs to the local server's dumps.run row and prints its
// answer, exiting non-zero on any reported failure. Used by exec-based
// schedulers that prefer `docker exec <c> pg-autodump trigger` over HTTP.
func runTrigger(stdout, stderr io.Writer, lookupenv func(string) (string, bool)) int {
	const request = "POST " + httpapi.DumpRunPath + " on LISTEN_ADDR"
	cfg, warns, err := config.Load(lookupenv)
	for _, w := range warns {
		fmt.Fprintln(stderr, "trigger: config warning:", string(w))
	}
	if err != nil {
		fmt.Fprintln(stderr, "trigger: invalid configuration:", err)
		return 1
	}
	url, err := probe.LocalURL(cfg.ListenAddr, httpapi.DumpRunPath)
	if err != nil {
		fmt.Fprintln(stderr, "trigger: "+listenAddrInvalid)
		return 1
	}
	// Bound on the server's worst-case total dump time, not SHUTDOWN_TIMEOUT
	// (a drain knob the operator may set low for unrelated reasons): a flat
	// DumpTimeout+slack would falsely time out a multi-database run.
	timeout := triggerTimeout(&cfg)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, http.NoBody)
	if err != nil {
		fmt.Fprintln(stderr, "trigger: "+request+" could not be built")
		return 1
	}
	if !cfg.AuthToken.IsZero() {
		req.Header.Set("Authorization", "Bearer "+cfg.AuthToken.Reveal())
	}
	resp, err := (&http.Client{Transport: localTransport, Timeout: timeout}).Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "trigger: %s %s\n", request, requestFailure(err))
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	return reportTrigger(stdout, stderr, resp)
}

// maxRunAnswer is above the largest dumps.run answer: DB_SPECS's 128 KiB
// holds at most 21845 entries, each under 160 bytes of JSON beside its names.
const maxRunAnswer = 8 << 20

// reportTrigger prints a run's `host/database: detail` lines to stdout, and
// a refusal as one stderr line naming its message, code and remediation,
// after the failed databases' `host/database: outcome` lines for
// dump_failed. It returns the exit code: 0 only for a readable 200.
func reportTrigger(stdout, stderr io.Writer, resp *http.Response) int {
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "application/json" {
		_, _ = io.Copy(stdout, io.LimitReader(resp.Body, maxRunAnswer))
		return 1
	}
	if resp.StatusCode == http.StatusOK {
		var run httpapi.DumpRun
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxRunAnswer)).Decode(&run); err != nil {
			fmt.Fprintln(stderr, "trigger: answered status 200 with an unreadable body")
			return 1
		}
		for _, db := range run.Databases {
			fmt.Fprintf(stdout, "%s/%s: %s\n", db.Host, db.Database, db.Detail)
		}
		return 0
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, httpwire.MaxEnvelopeBytes+1))
	e, err := httpwire.DecodeEnvelope(body)
	if err != nil {
		fmt.Fprintf(stderr, "trigger: refused with status %d and an unreadable error body\n", resp.StatusCode)
		return 1
	}
	var f httpapi.DumpFailure
	if e.Code == httpapi.CodeDumpFailed && json.Unmarshal(e.Detail, &f) == nil {
		for _, db := range f.Failures {
			fmt.Fprintf(stdout, "%s/%s: %s\n", db.Host, db.Database, db.Outcome)
		}
		if more := int(f.Failed) - len(f.Failures); more > 0 {
			fmt.Fprintf(stdout, "%d more databases failed; pg-autodump's log has a line for each\n", more)
		}
	}
	fmt.Fprintf(stderr, "trigger: %s (%s, status %d). %s\n", e.Message, e.Code, resp.StatusCode, e.Remediation)
	return 1
}

// cycleSlack covers connection setup, handler bookkeeping, and the post-dump
// retention prune, on top of the modeled dump time.
const cycleSlack = 30 * time.Second

// dumpTime models one cycle's dump work: specs dump in ceil(len/concurrency)
// serial waves, and each database is bounded by min(ProbeTimeoutCap,
// DumpTimeout) for the probe plus DumpTimeout for the dump. Saturating, so an
// operator-supplied DUMP_TIMEOUT can never wrap the bound negative.
func dumpTime(cfg *config.Config) time.Duration {
	concurrency := max(cfg.DumpConcurrency, 1)
	waves := 1 // at least one wave even with no specs configured
	if n := len(cfg.Specs); n > 0 {
		waves = (n + concurrency - 1) / concurrency
	}
	perDB := addSaturating(cfg.DumpTimeout, min(dump.ProbeTimeoutCap, cfg.DumpTimeout))
	return scaleSaturating(perDB, waves)
}

// cycleRuntime bounds one dump cycle's wall time, the gap the health lease
// tolerates between two verdict refreshes.
func cycleRuntime(cfg *config.Config) time.Duration {
	return addSaturating(dumpTime(cfg), cycleSlack)
}

// triggerTimeout bounds one dumps.run request so `trigger` waits out a real cycle
// without blocking forever. The server also executes any rerun demand queued
// during the cycle (at most cycleQueueCapacity) before responding, so the
// dump time is billed (1 + cycleQueueCapacity) times.
func triggerTimeout(cfg *config.Config) time.Duration {
	return addSaturating(cycleRuntime(cfg), scaleSaturating(dumpTime(cfg), cycleQueueCapacity))
}

const maxDuration = time.Duration(math.MaxInt64)

// scaleSaturating multiplies d by n, saturating at maxDuration. Non-positive
// operands contribute nothing.
func scaleSaturating(d time.Duration, n int) time.Duration {
	if d <= 0 || n <= 0 {
		return 0
	}
	if d > maxDuration/time.Duration(n) {
		return maxDuration
	}
	return d * time.Duration(n)
}

// addSaturating returns a+b for non-negative a and b, saturating at maxDuration.
func addSaturating(a, b time.Duration) time.Duration {
	if a > maxDuration-b {
		return maxDuration
	}
	return a + b
}

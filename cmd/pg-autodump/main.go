// Command pg-autodump is the composition root. With no argument it runs the
// HTTP server; `pg-autodump run` asks for a dump cycle in one-shot mode;
// `pg-autodump health` asks the server's GET /healthz for the Docker
// HEALTHCHECK; `pg-autodump trigger` POSTs to the local server's
// /api/dumps/run.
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
	"syscall"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/health/v2/probe"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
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
		ctx, stop := stopContext()
		defer stop()
		return runOnce(ctx, lookupenv)
	case "", "serve":
		ctx, stop := stopContext()
		defer stop()
		return runServer(ctx, stop, lookupenv)
	default:
		// The argument is not echoed: a Compose command slot can expand a secret.
		fmt.Fprintln(os.Stderr, "invalid subcommand at argument 1; want one of: serve, run, health, trigger")
		return 2
	}
}

// stopContext is the context a SIGINT or SIGTERM ends. serve and run take it
// before their first start-up step, so a stop during start-up ends the start by
// the subcommand's stop rule instead of the signal's default action.
func stopContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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

// bootHealth runs the startup preflight on ctx, reads the last-run record and
// records the boot verdict in st, returning the record the ticker shares and
// the verdict the listening line reports. A boot the record alone decided
// against gets its own Warn: in external-trigger mode no ticker speaks, and
// the failed cycle's own ERROR line is in the previous container's log. A
// failed preflight is not reported once ctx has ended: the caller then ends the
// start as a shutdown.
func bootHealth(ctx context.Context, cfg *config.Config, st *health.Status, log *slog.Logger) (startupRecord, bool) {
	preErr := obs.Preflight(ctx, cfg.DumpDir, cfg.Specs)
	if preErr != nil && ctx.Err() == nil {
		log.Error("health preconditions not met; booting unhealthy", "err", preErr)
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
// container user. A test of runServer or runOnce points it at its own folder.
var cycleDir = "/tmp/pg-autodump"

// cycleQueueCapacity is scheduler.Exclusive's rerun-queue depth, restated as a
// named constant because triggerTimeout bills one extra coalesced cycle per
// queue slot.
const cycleQueueCapacity = 1

// newCycleExclusive builds the cross-process cycle coordinator in dir: at most
// one dump cycle runs at a time per container, and a `run` request arriving
// mid-cycle queues (depth cycleQueueCapacity) instead of overlapping. Its gate
// is ctx (scheduler.WithGate): a start it decides after ctx ends, a queued
// rerun's included, is refused; a run in flight is the drain path's to cancel.
func newCycleExclusive(ctx context.Context, dir string, log *slog.Logger) (*scheduler.Exclusive, error) {
	if err := ensureCycleDir(dir, log); err != nil {
		return nil, err
	}
	return scheduler.NewExclusive(dir, scheduler.WithLogger(log),
		scheduler.WithGate(ctx.Done())), nil
}

// ensureCycleDir makes dir before scheduler.Exclusive puts the cycle lock in
// it. /tmp is shared with other principals: os.MkdirAll follows a planted
// symlink and its mode is only a request, while OpenDataDir has the kernel
// refuse the link, refuses a folder another uid owns and sets 0700 again on a
// folder it creates. The lock is no key, so who else can reach the folder is
// the operator's setup and only warns.
func ensureCycleDir(dir string, log *slog.Logger) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return fmt.Errorf("create cycle dir parent %s: %w", filepath.Dir(dir), err)
	}
	root, reach, err := filesafe.OpenDataDir(dir)
	if err != nil {
		return fmt.Errorf("create cycle dir %s: %w", dir, err)
	}
	if err := root.Close(); err != nil {
		return fmt.Errorf("close cycle dir %s: %w", dir, err)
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
		Last: rec.last, Known: rec.known, LastSuccess: rec.lastRun, Start: start,
		Gap: healthzLease(cfg).Duration(), Version: version,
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

// runServer runs the serve subcommand (the default with no argument) until
// ctx, the stop signal's context, ends; stop cancels ctx. It builds the slog
// handler, loads config, sets the health verdict from the startup preflight
// and the last-run record, wires the cycle lock, dump orchestrator, and HTTP
// server, reclaims crash-orphaned temp dumps, optionally starts the built-in
// ticker, then serves and drains any in-flight dump within ShutdownTimeout.
// A stop that lands during start-up ends it as a shutdown: through refuse when
// a step fails, or at the check after the boot preflight, whose failure only
// sets the boot verdict.
func runServer(ctx context.Context, stop context.CancelFunc, lookupenv func(string) (string, bool)) int {
	slogx.Setup(slogx.Options{})
	log := slog.Default()

	cfg, warns, err := config.Load(lookupenv)
	for _, w := range warns {
		log.Warn(string(w))
	}
	if err != nil {
		return refuse(ctx, log, "invalid configuration; refusing to start", "err", err)
	}
	if cfg.AuthToken.IsZero() {
		log.Warn(triggerOffWarning, "setting", "AUTH_TOKEN")
	}

	st := health.NewStatus(health.WithLogger(log))
	rec, healthy := bootHealth(ctx, &cfg, st, log)
	// A stop that has landed ends the start before the cycle setup and the
	// reclaim touch the cycle folder and the dump volume.
	if ctx.Err() != nil {
		return shutDown(ctx, log)
	}

	cycle, err := newCycleExclusive(ctx, cycleDir, log)
	if err != nil {
		return refuse(ctx, log, "cycle coordination unavailable; refusing to start", "err", err)
	}
	reclaimAtStartup(ctx, cycleDir, &cfg, log)

	guard := &dump.Guard{}
	reg, metrics := newRegistry(&cfg, rec, time.Now(), log)
	orch := newOrchestrator(&cfg, log, st, metrics)
	trigger := httpapi.NewTrigger(guard, cycle, orch)
	srv, err := httpapi.NewServer(&httpapi.Deps{
		AuthToken:    cfg.AuthToken,
		AllowedHosts: cfg.AllowedHosts,
		ListenAddr:   cfg.ListenAddr,
		Trigger:      trigger,
		Healthz:      health.CheckHandler(healthzChecks(st, &cfg)...),
		Readyz:       newReadiness(cfg.Specs, ctx.Done()),
		Metrics:      reg.Handler(),
		Log:          log,
	})
	if err != nil {
		return refuse(ctx, log, "API table refused; refusing to start", "err", err)
	}

	// Bind up front so a port-in-use error surfaces synchronously here rather
	// than asynchronously after serving has started.
	ln, err := httpserver.Listen(ctx, httpserver.ListenSetting{Name: "LISTEN_ADDR", Addr: cfg.ListenAddr})
	if err != nil {
		// The setting, not its value: LISTEN_ADDR may hold whatever an operator
		// pasted, and the line reaches the log. A value that bound is logged
		// below, as an address.
		return refuse(ctx, log, "bind failed", "setting", "LISTEN_ADDR", "err", err)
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

// refuse ends the start after a start-up step failed. Once ctx has ended the
// stop wins: the start ends as a shutdown (INFO, exit 0), and a fault that
// landed in the same instant is reported at the next start if it persists.
// Otherwise it logs msg with args at ERROR and exits 1.
func refuse(ctx context.Context, log *slog.Logger, msg string, args ...any) int {
	if ctx.Err() != nil {
		return shutDown(ctx, log)
	}
	log.Error(msg, args...)
	return 1
}

// shutDown ends a start a stop has ended: one INFO shutting down line naming
// the cause, exit 0.
func shutDown(ctx context.Context, log *slog.Logger) int {
	log.Info("shutting down", "cause", context.Cause(ctx))
	return 0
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

// runOnce implements `pg-autodump run`: a dump cycle in queue mode under the
// cross-process cycle lock until ctx, the stop signal's context, ends, whose
// exit code (exitForRun) is its verdict. It binds no listener and touches
// no server's health; AUTH_TOKEN and AUTH_TOKEN_FILE are still validated, so a
// refused one exits 1 before any backup. Each step before the cycle that fails
// ends the run through refuseRun.
func runOnce(ctx context.Context, lookupenv func(string) (string, bool)) int {
	slogx.Setup(slogx.Options{})
	log := slog.Default()

	cfg, warns, err := config.Load(lookupenv)
	for _, w := range warns {
		log.Warn(string(w))
	}
	if err != nil {
		return refuseRun(ctx, log, "invalid configuration; refusing to run", "err", err)
	}
	if preErr := obs.Preflight(ctx, cfg.DumpDir, cfg.Specs); preErr != nil {
		return refuseRun(ctx, log, "run preconditions not met; nothing dumped", "err", preErr)
	}

	cycle, err := newCycleExclusive(ctx, cycleDir, log)
	if err != nil {
		return refuseRun(ctx, log, "cycle coordination unavailable", "err", err)
	}
	results, outcome, err := newOrchestrator(&cfg, log, nil, nil).RunUnder(ctx, cycle.Run)
	return exitForRun(outcome, err, results, log)
}

// runStoppedMsg is a one-shot run's line for a stop that landed before its
// cycle started.
const runStoppedMsg = "shutdown signalled before the run started; nothing dumped"

// refuseRun ends a one-shot run after a step before its cycle failed, exit 1
// either way. Once ctx has ended the stop wins: the run logs runStoppedMsg at
// WARN, as a gated cycle does. Otherwise it logs msg with args at ERROR.
func refuseRun(ctx context.Context, log *slog.Logger, msg string, args ...any) int {
	if ctx.Err() != nil {
		log.Warn(runStoppedMsg)
		return 1
	}
	log.Error(msg, args...)
	return 1
}

// exitForRun maps a one-shot cycle to its exit code: 0 when its own cycle
// reported every database ok, or when a busy cycle recorded its request or
// already held one; 1 when the closed shutdown gate refused the start,
// coordination failed and nothing ran (err, beside OutcomeNone), or a
// database failed. Reruns the holder serves report in its own log.
func exitForRun(outcome scheduler.Outcome, err error, results []dump.Result, log *slog.Logger) int {
	switch outcome {
	case scheduler.OutcomeQueued:
		log.Info("dump cycle already in flight; rerun request recorded", "outcome", outcome.String())
		return 0
	case scheduler.OutcomeDiscarded:
		log.Info("dump cycle already in flight; a rerun is already pending", "outcome", outcome.String())
		return 0
	case scheduler.OutcomeGated:
		log.Warn(runStoppedMsg)
		return 1
	case scheduler.OutcomeNone:
		log.Error("cycle coordination failed; nothing ran", "err", err)
		return 1
	case scheduler.OutcomeRan, scheduler.OutcomeRanQueued, scheduler.OutcomeSkipped:
		// OutcomeSkipped is RunOrSkip's: queue-mode Run never answers it.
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
func reclaimAtStartup(ctx context.Context, cycleDir string, cfg *config.Config, log *slog.Logger) {
	lock, ok, err := scheduler.TryLock(filepath.Join(cycleDir, scheduler.ExclusiveLockName))
	if err != nil || !ok {
		return
	}
	defer lock.Unlock()
	dump.ReclaimOrphans(ctx, cfg.DumpDir, cfg.Specs, log)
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
	scheduler.RunLoop(ctx, func(context.Context) {
		what := "scheduled dump"
		if startup {
			what = "startup dump"
			log.Info("startup dump due; no fully successful cycle within one interval at boot")
		}
		switch _, outcome, err := trigger.Run(); {
		case err != nil:
			log.Error(what+" failed; cycle coordination error", "err", err)
		case outcome == scheduler.OutcomeGated:
			log.Info(what + " skipped; shutting down")
		case outcome == scheduler.OutcomeSkipped:
			log.Warn(what + " skipped; a run is already in progress")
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
		if len(run.Databases) == 0 {
			fmt.Fprintln(stderr, "trigger: answered status 200 with no database")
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
		waves = 1 + (n-1)/concurrency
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

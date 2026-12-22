// Package dump is the core of pg-autodump: it orchestrates one dump run,
// drives the pg boundary to stream a network pg_dump per database, verifies
// each dump locally, atomically replaces the previous good file, and
// reports a typed result per database. It defines the narrow interface it
// consumes (PGTool) so the logic is testable against fakes.
package dump

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// ProbeTimeoutCap bounds the per-database reachability probe so a dead host
// classifies as connect_error quickly instead of consuming the dump budget.
// Exported so the trigger client's worst-case wait model (cmd/pg-autodump
// triggerTimeout) consumes the same constant the orchestrator enforces and the
// two can never drift.
const ProbeTimeoutCap = 10 * time.Second

// HealthSink receives each cycle's verdict: true when every configured
// database dumped and verified, false otherwise. *health.Status satisfies it.
type HealthSink interface {
	Set(ok bool)
}

// Recorder receives each cycle's results, one per DB_SPECS entry in order.
type Recorder interface {
	// CountDumps counts every result, a cycle shutdown cut short included.
	CountDumps(results []Result)
	// RecordVerdict records a cycle that ran to its end at end; a cycle
	// shutdown cut short has no verdict and is not passed.
	RecordVerdict(results []Result, end time.Time)
}

// Params configures an Orchestrator. The pg boundary is injected; the rest are
// validated config values.
type Params struct {
	PG     PGTool
	Logger *slog.Logger
	Now    func() time.Time // injectable clock; defaults to time.Now
	// Health receives the verdict of every cycle; nil records no health.
	Health HealthSink
	// Metrics receives every cycle's results; nil records none.
	Metrics     Recorder
	DumpDir     string
	Specs       []spec.DBSpec
	DumpTimeout time.Duration
	Concurrency int
	Keep        int
	FreeKBWarn  int64
}

// Orchestrator owns a dump run: split valid from invalid specs, drive the
// bounded worker pool, and return one Result per spec in spec order.
type Orchestrator struct {
	pg          PGTool
	log         *slog.Logger
	now         func() time.Time
	freeSpace   func(string) (int64, error) // injectable disk-space probe; defaults to statfsFreeKB
	stamp       *scheduler.Stamp
	health      HealthSink
	metrics     Recorder
	dumpDir     string
	specs       []spec.DBSpec
	dumpTimeout time.Duration
	concurrency int
	keep        int
	freeKBWarn  int64
}

// New builds an Orchestrator from validated params.
func New(p *Params) *Orchestrator {
	now := p.Now
	if now == nil {
		now = time.Now
	}
	log := p.Logger
	if log == nil {
		log = slog.Default()
	}
	dir := absDumpDir(p.DumpDir)
	return &Orchestrator{
		pg:          p.PG,
		log:         log,
		now:         now,
		freeSpace:   statfsFreeKB,
		stamp:       scheduler.NewStamp(StampPath(dir)),
		health:      p.Health,
		metrics:     p.Metrics,
		dumpDir:     dir,
		specs:       p.Specs,
		dumpTimeout: p.DumpTimeout,
		concurrency: p.Concurrency,
		keep:        max(1, p.Keep),
		freeKBWarn:  p.FreeKBWarn,
	}
}

// absDumpDir resolves the configured dump directory to an absolute path
// once, on the single-threaded construction path, so every cycle opens the
// same folder whatever the process's current directory is. A failing
// os.Getwd leaves the value as configured rather than guessing.
func absDumpDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// Run executes every spec and returns one Result per database in spec order;
// invalid and duplicate specs get a Result without a dispatch. It must be the
// only run in flight (the in-process guard and the cycle lock), since it first
// sweeps the filesafe temps in DUMP_DIR's root and server folders. It opens
// DUMP_DIR once (CreateDumpDir) and sweeps, stages, publishes and prunes
// through that root; a cycle that cannot open it fails each database whose
// probe passes with mkdir_failed. A cycle with a verdict that opened DUMP_DIR
// records it (recordCycle); one that shutdown cuts short records none.
func (o *Orchestrator) Run(ctx context.Context) []Result {
	root, rootErr := CreateDumpDir(o.dumpDir)
	if rootErr == nil {
		defer func() { _ = root.Close() }()
		reclaimOrphans(ctx, root, o.specs, o.log)
	}
	o.checkDiskSpace()

	results := make([]Result, len(o.specs))
	valid := make([]spec.DBSpec, 0, len(o.specs))
	validPos := make([]int, 0, len(o.specs))

	for i, s := range o.specs {
		if s.Invalid != "" {
			results[i] = invalidResult(&s)
			continue
		}
		valid = append(valid, s)
		validPos = append(validPos, i)
	}

	if len(valid) > 0 {
		n := clamp(o.concurrency, 1, len(valid))
		sub := runPool(ctx, n, valid, func(ctx context.Context, s *spec.DBSpec) Result {
			return o.dumpOne(ctx, s, root, rootErr)
		})
		for j, r := range sub {
			results[validPos[j]] = r
		}
	}

	okN, failedN := tally(results)
	if o.metrics != nil {
		o.metrics.CountDumps(results)
	}

	// A cycle cut short by shutdown has no verdict: this ctx is cancelled only
	// by the drain's CancelInFlight or a one-shot run's signal, and killed dumps
	// are an operator action (levelFor). Recording one would leave a container
	// recreated mid-cycle unhealthy until the next trigger, so the previous
	// verdict stands and the drain owns shutdown health. The cycle
	// complete record states a verdict, so it is never written here.
	if ctx.Err() != nil {
		o.log.Warn("dump cycle cut short", "total", len(results), "ok", okN, "failed", failedN)
		return results
	}
	o.log.Info("dump cycle complete", "total", len(results), "ok", okN, "failed", failedN)
	ok := CycleOK(results)
	if rootErr == nil {
		o.recordCycle(ok)
	}
	if o.health != nil {
		o.health.Set(ok)
	}
	if o.metrics != nil {
		o.metrics.RecordVerdict(results, o.now())
	}
	return results
}

// tally counts the ok and the failed results.
func tally(results []Result) (okN, failedN int) {
	for i := range results {
		if results[i].OK() {
			okN++
		} else {
			failedN++
		}
	}
	return okN, failedN
}

// RunUnder runs the cycle through coordinate, a scheduler.Exclusive's Run or
// RunOrSkip, which calls its job synchronously, one call at a time. It returns
// the first cycle's results (nil when none ran), the outcome, and an error
// only beside scheduler.OutcomeNone, when nothing ran and no request was
// recorded. Beside any other outcome the error is the counter file's: it is
// logged as one WARN, "cycle queue file failed", with the outcome and error.
func (o *Orchestrator) RunUnder(ctx context.Context, coordinate func(func() error) (scheduler.Outcome, error)) ([]Result, scheduler.Outcome, error) {
	var first []Result
	ran := false
	outcome, err := coordinate(func() error {
		results := o.Run(ctx)
		if !ran {
			first, ran = results, true
		}
		return nil
	})
	if err != nil && outcome != scheduler.OutcomeNone {
		o.log.Warn("cycle queue file failed", "outcome", outcome.String(), "err", err)
		err = nil
	}
	return first, outcome, err
}

// recordCycle persists the cycle outcome for the next boot's startup-dump
// decision. Run calls it only for a cycle that opened DUMP_DIR, so a refused
// one (a symbolic link there, for one) writes nothing through it. Single
// writer by operational contract: every caller runs inside the cross-process
// Exclusive cycle lock, so the server and an exec'd `pg-autodump run` never
// record concurrently. A failed write is logged at WARN and never fails the
// cycle's own result.
func (o *Orchestrator) recordCycle(ok bool) {
	if err := o.stamp.Record(ok); err != nil {
		o.log.Warn("cannot record the cycle outcome",
			"setting", "DUMP_DIR", "record", stampName, "reason", FSFailure(err))
	}
}

// dumpOne probes one database and, when the probe passes, dumps it through
// dumpTo. Safe for concurrent use across the worker pool.
func (o *Orchestrator) dumpOne(ctx context.Context, s *spec.DBSpec, root *os.Root, rootErr error) Result {
	conn := Conn{Host: s.Host, Port: s.Port, DBName: s.DBName, User: s.User}
	start := o.now()

	probeCtx, cancelProbe := context.WithTimeout(ctx, min(ProbeTimeoutCap, o.dumpTimeout))
	major, kind, perr := o.pg.Probe(probeCtx, conn)
	probeStop := probeCtx.Err()
	cancelProbe()

	if errors.Is(perr, scheduler.ErrGroupSurvived) {
		res := survivedResult("psql", perr)
		res.Host, res.Port, res.DBName, res.Duration = s.Host, s.Port, s.DBName, o.now().Sub(start)
		return o.finish(&res, nil)
	}
	if kind != FailNone || perr != nil {
		// Only a FailNone error can be the context's: a classified kind's error
		// is the boundary's own, and a dial timeout must stay connect_error. An
		// ended probe context wins over a FailNone error, which can be the
		// stop's kill reaching psql as a plain signal.
		var ctxErr error
		if kind == FailNone {
			ctxErr = cmp.Or(probeStop, perr)
		}
		reason := classify(0, ctxErr, kind)
		detail := string(reason)
		if reason == reasonOther && perr != nil {
			detail = perr.Error()
		}
		return o.finish(&Result{
			Host: s.Host, Port: s.Port, DBName: s.DBName, Reason: reason,
			Detail: detail, ServerVersion: major, Duration: o.now().Sub(start),
		}, perr)
	}

	dumpCtx, cancelDump := context.WithTimeout(ctx, o.dumpTimeout)
	defer cancelDump()
	res := o.dumpTo(dumpCtx, root, rootErr, s, conn, start)
	res.Host, res.Port, res.DBName, res.ServerVersion = s.Host, s.Port, s.DBName, major
	return o.finish(&res, nil)
}

// dumpTo stages, verifies and publishes s's dump in its server folder under
// root, the cycle's DUMP_DIR, or fails with rootErr when the cycle could not
// open it, and prunes after a good dump. An ended ctx wins over a failure that
// is neither a tool's own verdict nor a failed final rename (abortOr). The
// result carries its duration, timed before the prune, and no identity.
func (o *Orchestrator) dumpTo(ctx context.Context, root *os.Root, rootErr error, s *spec.DBSpec, conn Conn, start time.Time) Result {
	failed := func(r *Result) Result {
		res := abortOr(ctx, r)
		res.Duration = o.now().Sub(start)
		return res
	}
	if rootErr != nil {
		return failed(&Result{
			Reason: reasonMkdirFailed,
			Detail: "DUMP_DIR: cannot set up the dump folder (" + FSFailure(rootErr) + "); this database was not dumped",
		})
	}
	// Qualify the artifact by its server: DUMP_DIR/<host>_<port>/<dbname>.dump,
	// so two databases sharing a name on different servers can never map to
	// one file.
	serverDir := spec.ServerDir(s.Host, s.Port)
	dir, err := ensureServerDir(root, serverDir)
	if err != nil {
		return failed(&Result{
			Reason: reasonMkdirFailed,
			Detail: "DUMP_DIR: cannot set up the server folder " + serverDir + " (" + FSFailure(err) + "); this database was not dumped",
		})
	}
	defer func() { _ = dir.Close() }()

	name, detail := o.dumpName(dir, serverDir, s.DBName, start)
	if name == "" {
		return failed(&Result{Reason: reasonOther, Detail: detail})
	}
	res := stageAndReplace(ctx, o.pg, dir, name, conn)
	res.Duration = o.now().Sub(start)
	if res.Reason == ReasonOK && o.keep > 1 {
		o.prune(dir, serverDir, s.DBName, name, res.owner, start)
	}
	return res
}

// dumpName logs clockBehindMsg, before anything is staged, when nextDumpName
// finds one of db's own dumps dated past the run's start second; with no
// name, detail is the failed result's text.
func (o *Orchestrator) dumpName(dir *os.Root, serverDir, db string, start time.Time) (name, detail string) {
	name, aheadSecs, err := nextDumpName(dir, db, o.keep, start)
	switch {
	case errors.Is(err, errNoDumpName):
		return "", err.Error()
	case err != nil:
		return "", "DUMP_DIR: cannot list the server folder " + serverDir + " (" + FSFailure(err) +
			"); this database was not dumped"
	case aheadSecs > 0:
		o.log.Warn(clockBehindMsg, "setting", "DUMP_DIR", "server", serverDir, "db", db, "ahead_s", aheadSecs)
	}
	return name, ""
}

// prune runs pruneOldDumps after a good dump, published, of the run that
// started at start, owned by owner, and logs a failure or the count removed.
func (o *Orchestrator) prune(dir *os.Root, serverDir, db, published string, owner uint32, start time.Time) {
	removed, err := pruneOldDumps(dir, db, o.keep, published, owner, start)
	switch {
	case err != nil:
		o.log.Warn("dump retention prune failed", "setting", "DUMP_DIR", "server", serverDir, "db", db,
			"keep", o.keep, "reason", FSFailure(err))
	case removed > 0:
		o.log.Info("pruned old dumps", "db", db, "keep", o.keep, "removed", removed)
	}
}

func (o *Orchestrator) finish(r *Result, diagErr error) Result {
	attrs := []any{
		"host", r.Host, "db", r.DBName, "reason", string(r.Reason),
		"bytes", r.Bytes, "duration_s", r.Duration.Seconds(),
	}
	if r.ServerVersion > 0 {
		attrs = append(attrs, "server_version", r.ServerVersion)
	}
	if r.Reason != ReasonOK && r.Detail != "" {
		attrs = append(attrs, "detail", r.Detail)
	}
	if diagErr != nil && diagErr.Error() != r.Detail {
		attrs = append(attrs, "err", diagErr)
	}
	if r.cause != nil {
		attrs = append(attrs, "err", r.cause)
	}
	o.log.Log(context.Background(), levelFor(r.Reason), "dump "+string(r.Reason), attrs...)
	r.cause = nil
	return *r
}

// invalidResult builds the Result for a spec that failed validation. A
// duplicate keeps its fields, which all passed validation.
func invalidResult(s *spec.DBSpec) Result {
	if s.Duplicate {
		return Result{Host: s.Host, Port: s.Port, DBName: s.DBName, Reason: ReasonDuplicate, Detail: s.Invalid}
	}
	return Result{Host: InvalidEntry, DBName: InvalidEntry, Reason: ReasonInvalid, Detail: s.Invalid}
}

// InvalidEntry is the host, server and database name every malformed DB_SPECS
// entry is reported under, in the POST /api/dumps/run answer and the /metrics labels.
// Nothing from the entry is used instead: an operator who pastes a .pgpass row
// would otherwise publish its password. The '<' is outside the host grammar,
// so no valid entry shares it.
const InvalidEntry = "<invalid>"

// Identity is the (server, db) label pair /metrics gives s.
func Identity(s *spec.DBSpec) (server, db string) {
	if s.Invalid != "" && !s.Duplicate {
		return InvalidEntry, InvalidEntry
	}
	return spec.ServerDir(s.Host, s.Port), s.DBName
}

// Server is the /metrics server label of r, matching Identity for its spec.
func (r *Result) Server() string {
	if r.Host == InvalidEntry {
		return InvalidEntry
	}
	return spec.ServerDir(r.Host, r.Port)
}

// levelFor maps a Reason to the slog level its log line should use.
func levelFor(r Reason) slog.Level {
	switch r {
	case ReasonOK:
		return slog.LevelInfo
	case ReasonInvalid, ReasonDuplicate, reasonSkipped, reasonKilled:
		// reasonKilled comes only from a graceful shutdown cancelling an
		// in-flight dump: an expected operator action, not a dump failure.
		return slog.LevelWarn
	default:
		return slog.LevelError
	}
}

// clamp constrains v to [lo, hi]; the sole caller passes lo=1 <= hi.
func clamp(v, lo, hi int) int {
	return min(hi, max(lo, v))
}

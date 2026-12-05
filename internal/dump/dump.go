// Package dump is the core of pg-autodump: it orchestrates one dump run,
// drives the pg boundary to stream a network pg_dump per database, verifies
// each dump locally, atomically replaces the previous good file, and
// reports a typed result per database. It defines the narrow interface it
// consumes (PGTool) so the logic is testable against fakes.
package dump

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/scheduler/v2"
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
	// serverDir serializes the per-server custody sequence in ensureServerDir
	// (its create and mode-repair must not interleave across two workers
	// naming the same directory).
	serverDir sync.Mutex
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
// once, on the single-threaded construction path. ensureServerDir's custody
// check refuses a relative dir on purpose — its verdict would otherwise
// depend on the process's current directory, which another goroutine could
// change between check and write. A failing os.Getwd leaves the value as
// configured rather than guessing; the custody check then reports it.
func absDumpDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// Run executes every spec and returns one Result per database in spec order;
// invalid and duplicate specs yield a Result without being dispatched. It must
// be the only run in flight (callers hold the in-process guard and the cycle
// lock), because it first reclaims every temp file as a crash orphan. A cycle
// with a verdict ends with the "dump cycle complete" record and writes
// CycleOK to the last-run record, the health sink and the metrics. A cycle
// shutdown cut short logs "dump cycle cut short" instead and records no
// verdict, so the previous one stands.
func (o *Orchestrator) Run(ctx context.Context) []Result {
	ReclaimOrphans(ctx, o.dumpDir, o.log)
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
		sub := runPool(ctx, n, valid, o.dumpOne)
		for j, r := range sub {
			results[validPos[j]] = r
		}
	}

	var okN, failedN int
	for i := range results {
		if results[i].OK() {
			okN++
		} else {
			failedN++
		}
	}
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
	o.recordCycle(ok)
	if o.health != nil {
		o.health.Set(ok)
	}
	if o.metrics != nil {
		o.metrics.RecordVerdict(results, o.now())
	}
	return results
}

// recordCycle persists the cycle outcome for the next boot's startup-dump
// decision. Single writer by operational contract: every caller runs inside
// the cross-process Exclusive cycle lock, so the server and an exec'd
// `pg-autodump run` never record concurrently. A failed write costs one
// redundant future startup dump, never the cycle's own result.
func (o *Orchestrator) recordCycle(ok bool) {
	if err := o.stamp.Record(ok); err != nil {
		o.log.Warn("cannot record the cycle outcome; next boot fires a startup dump",
			"path", StampPath(o.dumpDir), "err", err)
	}
}

// dumpOne probes one database, then (on success) stages, verifies, and
// atomically replaces its dump file. Safe for concurrent use across the
// worker pool.
func (o *Orchestrator) dumpOne(ctx context.Context, s *spec.DBSpec) Result {
	conn := Conn{Host: s.Host, Port: s.Port, DBName: s.DBName, User: s.User}
	start := o.now()

	probeCtx, cancelProbe := context.WithTimeout(ctx, min(ProbeTimeoutCap, o.dumpTimeout))
	major, kind, perr := o.pg.Probe(probeCtx, conn)
	probeErr := probeCtx.Err()
	cancelProbe()

	if kind != FailNone || perr != nil {
		reason := classify(0, probeErr, kind)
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

	// Qualify the artifact by its server: DUMP_DIR/<host>_<port>/<dbname>.dump,
	// so two databases sharing a name on different servers can never map to
	// one file.
	dir := filepath.Join(o.dumpDir, spec.ServerDir(s.Host, s.Port))
	if err := o.ensureServerDir(dir); err != nil {
		return o.finish(&Result{
			Host: s.Host, Port: s.Port, DBName: s.DBName, Reason: reasonMkdirFailed,
			Detail:        "cannot create server dir " + dir + ": " + err.Error(),
			ServerVersion: major, Duration: o.now().Sub(start),
		}, nil)
	}

	res := stageAndReplace(dumpCtx, o.pg, dir, dumpFileName(s.DBName, o.keep, start), conn)
	res.Host = s.Host
	res.Port = s.Port
	res.DBName = s.DBName
	res.ServerVersion = major
	res.Duration = o.now().Sub(start)

	if res.Reason == ReasonOK && o.keep > 1 {
		if removed, err := pruneOldDumps(dir, s.DBName, o.keep); err != nil {
			o.log.Warn("dump retention prune failed", "db", s.DBName, "keep", o.keep, "err", err)
		} else if removed > 0 {
			o.log.Info("pruned old dumps", "db", s.DBName, "keep", o.keep, "removed", removed)
		}
	}
	return o.finish(&res, nil)
}

// ensureServerDir establishes the per-server subdirectory that will receive
// this database's dump, and PROVES it came out owner-only.
//
// A wide mode here (an inheritable group-write ACL can store 0770 for a
// 0o700 mkdir, measured on a ZFS nfs4acl dataset) would make the full
// contents of every dumped database readable by anything sharing the
// container's group, with nothing logged. EnsurePrivateDir also refuses a
// planted symlink and a directory owned by another uid.
//
// DUMP_DIR itself keeps a plain MkdirAll at 0700: it is the operator's mount
// point, and refusing to start because a bind-mounted /dumps came in
// group-readable would break deployments that work today.
//
// The mutex serializes create-then-repair across the worker pool: without
// it, a worker that loses the mkdir race could stat between the winner's
// mkdir and its mode repair, see the widened mode, and correctly refuse to
// adopt it — failing that database's dump with mkdir_failed for no reason.
// The lock spans only the mkdir and fstat/fchmod pair, never a dump.
//
// WithRepairOwnedDir narrows a pre-existing directory rather than refusing
// it: these per-server directories are the app's own past output (an
// earlier release created them with a plain MkdirAll), so on a widening
// dataset they already sit at 0770. The repair is sound because
// EnsurePrivateDir has already proved our own euid owns the directory.
func (o *Orchestrator) ensureServerDir(dir string) error {
	o.serverDir.Lock()
	defer o.serverDir.Unlock()

	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	_, err := filesafe.EnsurePrivateDir(dir,
		filesafe.WithLogger(o.log), filesafe.WithRepairOwnedDir(true))
	return err
}

// finish logs a result and returns it by value so callers can
// `return o.finish(&res, nil)`. diagErr is an optional probe diagnostic
// recorded in the log line only, never in r.Detail, so the HTTP response
// body is unchanged while the log keeps the root cause.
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
	o.log.Log(context.Background(), levelFor(r.Reason), "dump "+string(r.Reason), attrs...)
	return *r
}

// invalidResult builds the Result for a spec that failed validation.
func invalidResult(s *spec.DBSpec) Result {
	reason := ReasonInvalid
	if s.Duplicate {
		reason = ReasonDuplicate
	}
	return Result{Host: s.Host, Port: s.Port, DBName: ResultDB(s), Reason: reason, Detail: s.Invalid}
}

// invalidDBName is the DBName of a Result for an entry that failed to parse
// before a database name was read. The raw entry is never used instead: an
// operator who pastes a .pgpass row into DB_SPECS would otherwise publish its
// password as a metrics label and in the POST /dump response.
const invalidDBName = "<invalid>"

// ResultDB is the DBName every Result for s carries: the parsed name, or
// invalidDBName when an invalid entry has none.
func ResultDB(s *spec.DBSpec) string {
	if s.DBName == "" {
		return invalidDBName
	}
	return s.DBName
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

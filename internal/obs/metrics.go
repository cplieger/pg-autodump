package obs

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/spec"
)

const metricsPrefix = "pg_autodump"

// perDB are the labels of every per-database series.
var perDB = []string{"server", "db"}

// Metrics holds the series a dump cycle sets.
type Metrics struct {
	dumps     *measure.LabeledCounter
	dumpOK    *measure.LabeledGauge
	duration  *measure.LabeledGauge
	cycleTime *measure.Gauge
	cycleOK   *measure.Gauge
	deadline  *measure.Gauge
	gap       time.Duration
}

var _ dump.Recorder = (*Metrics)(nil)

// database is the label pair every per-database series carries: server is
// the folder its dumps land in, under DUMP_DIR.
type database struct{ server, db string }

func databaseOf(r *dump.Result) database {
	return database{server: r.Server(), db: r.DBName}
}

// Boot is what the server knows at start.
type Boot struct {
	Start time.Time
	// LastSuccess is the ticker's LoopOptions.Last: when the timer counts the
	// last fully successful cycle from, zero for none.
	LastSuccess time.Time
	// Last is the last-run record read at boot; Known is false when there is
	// none.
	Last scheduler.RunRecord
	// Version is the running build's, served in build_info.
	Version string
	// Gap is how long after a fully successful cycle the next one is due; 0
	// while the built-in timer is off.
	Gap   time.Duration
	Known bool
}

// NewRegistry builds the registry GET /metrics serves and the Metrics every
// cycle records into. Every entry of specs has its counters and last-result
// gauge from the start; boot.Last seeds the last-result and last-cycle gauges,
// a failed record every entry failed, since it names no database. A duration
// has no series until this process measures one, since 0 would read as a
// measured dump. The cycle deadline is boot.Gap after boot.LastSuccess, or
// after boot.Start when that is zero, so it counts from where the timer does.
// Each scrape reads dumpDir; log gets its read failures.
func NewRegistry(dumpDir string, specs []spec.DBSpec, boot *Boot, log *slog.Logger) (*measure.Registry, *Metrics) {
	last, known := boot.Last, boot.Known
	dbs := make([]database, len(specs))
	seeds := make([][]string, len(specs))
	for i := range specs {
		server, db := dump.Identity(&specs[i])
		dbs[i] = database{server: server, db: db}
		seeds[i] = []string{server, db}
	}
	reasons := make([]string, 0, len(dump.Reasons()))
	for _, r := range dump.Reasons() {
		reasons = append(reasons, string(r))
	}
	m := &Metrics{
		dumps: measure.NewLabeledCounter("dumps_total",
			"Dumps by database and result.", measure.UnitCount, append(slices.Clone(perDB), "result"),
			measure.WithSeed(seeds...), measure.WithValues("result", reasons...)),
		dumpOK: measure.NewLabeledGauge("dump_ok",
			"1 unless the database's latest dump failed; 0 for every database after a restart that read a failed last-run record.",
			measure.UnitNone, perDB),
		duration: measure.NewLabeledGauge("dump_duration_seconds",
			"How long the database's latest dump attempt took; absent until the first attempt since the process started.",
			measure.UnitSeconds, perDB),
		cycleTime: measure.NewGauge("last_cycle_timestamp_seconds",
			"Unix time the latest dump cycle ended; read from the last-run record at start.", measure.UnitSeconds),
		cycleOK: measure.NewGauge("last_cycle_ok",
			"1 when every database dumped and verified in the latest cycle, else 0.", measure.UnitNone),
		deadline: measure.NewGauge("cycle_deadline_timestamp_seconds",
			"Unix time by which the next fully successful dump cycle is due; 0 while DUMP_INTERVAL is off.", measure.UnitSeconds),
		gap: boot.Gap,
	}
	buildInfo := measure.NewInfo("build_info",
		"Always 1; version is the running build's release tag.", []string{"version"})
	buildInfo.Set(boot.Version)
	reg := measure.NewRegistry(metricsPrefix)
	reg.MustRegister(m.dumps, m.dumpOK, m.duration, m.cycleTime, m.cycleOK, m.deadline,
		buildInfo, newDumpDirCollector(dumpDir, specs, log))

	okSeed := 1.0
	if known && !last.OK {
		okSeed = 0
	}
	for _, d := range dbs {
		m.dumpOK.Set(okSeed, d.server, d.db)
	}
	if known {
		m.cycleTime.Set(unixSeconds(last.Time))
		m.cycleOK.Set(digit(last.OK))
	}
	lastSuccess := boot.Start
	if !boot.LastSuccess.IsZero() {
		lastSuccess = boot.LastSuccess
	}
	m.setDeadline(lastSuccess)
	return reg, m
}

// newDumpDirCollector reads the dump directory at each scrape, so its series
// survive a restart and count dumps an exec'd `pg-autodump run` wrote. A run
// commits only a verified dump under its final name, so the newest file's
// size is the latest verified dump's, unless an operator put a file under one
// of the names. A database whose folder read fails keeps its last values
// while the others stay fresh, and a failed DUMP_DIR read holds them all.
// log gets one line when a database's folder read starts failing and one
// when it reads again.
func newDumpDirCollector(dumpDir string, specs []spec.DBSpec, log *slog.Logger) *measure.Collector {
	newest := measure.NewGaugeDesc("newest_dump_timestamp_seconds",
		"Modification time of the database's newest verified dump under DUMP_DIR; absent until its first dump.",
		measure.UnitSeconds, perDB)
	size := measure.NewGaugeDesc("dump_bytes",
		"Size in bytes of the database's newest verified dump under DUMP_DIR; absent until its first dump.",
		measure.UnitBytes, perDB)
	free := measure.NewGaugeDesc("dump_dir_free_bytes",
		"Bytes free to the container user on the filesystem holding DUMP_DIR.", measure.UnitBytes, nil)
	reads := &folderReads{log: log, failing: make(map[database]bool)}
	return measure.NewCollector(func(_ context.Context, e *measure.Emitter) error {
		// Read before the folders: NewestDump reads a gone DUMP_DIR as no
		// dump yet, which would drop every database's series.
		bytes, err := dump.FreeBytes(dumpDir)
		if err != nil {
			return err
		}
		e.Emit(free, float64(bytes))
		now := time.Now() // one cutoff for every database of this scrape
		for i := range specs {
			s := &specs[i]
			if s.Invalid != "" {
				continue
			}
			d := database{server: spec.ServerDir(s.Host, s.Port), db: s.DBName}
			info, found, err := dump.NewestDump(dumpDir, s, now)
			reads.note(d, err)
			switch {
			case err != nil:
				e.EmitLast(newest, d.server, d.db)
				e.EmitLast(size, d.server, d.db)
			case found:
				e.Emit(newest, unixSeconds(info.ModTime()), d.server, d.db)
				e.Emit(size, float64(info.Size()), d.server, d.db)
			}
		}
		return nil
	}, newest, size, free)
}

// folderReads remembers which databases' folder reads are failing, so a
// failure logs when it starts and when it ends, never on every scrape.
type folderReads struct {
	log     *slog.Logger
	failing map[database]bool // guarded by mu
	mu      sync.Mutex
}

// note records the outcome of d's latest folder read. It logs while holding
// mu, so concurrent scrapes log their transitions in the order they happen.
func (r *folderReads) note(d database, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if (err != nil) == r.failing[d] {
		return
	}
	if err != nil {
		r.failing[d] = true
		r.log.Warn("cannot read a database's dump folder",
			"setting", "DUMP_DIR", "server", d.server, "db", d.db, "reason", dump.FSFailure(err))
		return
	}
	delete(r.failing, d)
	r.log.Info("database dump folder readable again", "setting", "DUMP_DIR", "server", d.server, "db", d.db)
}

// CountDumps counts every result, a cycle shutdown cut short included.
func (m *Metrics) CountDumps(results []dump.Result) {
	for i := range results {
		d := databaseOf(&results[i])
		m.dumps.Inc(d.server, d.db, string(results[i].Reason))
	}
}

// RecordVerdict sets the gauges from a cycle with a verdict. A database is ok
// only when every result for it is, so a duplicate entry keeps it failed as
// long as the cycle reports failed.
func (m *Metrics) RecordVerdict(results []dump.Result, end time.Time) {
	ok := make(map[database]bool, len(results))
	for i := range results {
		r := &results[i]
		d := databaseOf(r)
		prev, seen := ok[d]
		ok[d] = r.OK() && (prev || !seen)
		if r.Reason == dump.ReasonInvalid || r.Reason == dump.ReasonDuplicate {
			continue
		}
		m.duration.Set(r.Duration.Seconds(), d.server, d.db)
	}
	for d, v := range ok {
		m.dumpOK.Set(digit(v), d.server, d.db)
	}
	m.cycleTime.Set(unixSeconds(end))
	cycleOK := dump.CycleOK(results)
	m.cycleOK.Set(digit(cycleOK))
	if cycleOK {
		m.setDeadline(end)
	}
}

// setDeadline dates the cycle deadline one gap after a success at
// lastSuccess; with no gap it stays 0.
func (m *Metrics) setDeadline(lastSuccess time.Time) {
	if m.gap > 0 {
		m.deadline.Set(unixSeconds(lastSuccess.Add(m.gap)))
	}
}

// unixSeconds avoids UnixNano, which overflows past 2262 and a saturated gap
// reaches it.
func unixSeconds(t time.Time) float64 {
	return float64(t.Unix()) + float64(t.Nanosecond())/float64(time.Second)
}

func digit(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

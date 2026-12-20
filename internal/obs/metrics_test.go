package obs

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// fakeDump is the archive fakePG writes; its length is the dump size the
// page must report.
const fakeDump = "PGDMP-fake"

// fakePG answers every database but those on host "down", whose probe is
// refused.
type fakePG struct{}

func (fakePG) Probe(_ context.Context, c dump.Conn) (int, dump.FailKind, error) {
	if c.Host == "down" {
		return 0, dump.FailConnect, nil
	}
	return 18, dump.FailNone, nil
}

func (fakePG) Dump(_ context.Context, _ dump.Conn, w io.Writer) (int, string, error) {
	_, _ = io.WriteString(w, fakeDump)
	return 0, "", nil
}

func (fakePG) VerifyTOC(context.Context, string) error { return nil }

// downPG refuses every probe, as a database server that went away does.
type downPG struct{ fakePG }

func (downPG) Probe(context.Context, dump.Conn) (int, dump.FailKind, error) {
	return 0, dump.FailConnect, nil
}

// runCycle runs one cycle over specs through the real orchestrator, recording
// into m.
func runCycle(ctx context.Context, t *testing.T, dumpDir string, specs []spec.DBSpec, m *Metrics) {
	t.Helper()
	runCycleWith(ctx, t, fakePG{}, dumpDir, specs, m)
}

func runCycleWith(ctx context.Context, t *testing.T, pg dump.PGTool, dumpDir string, specs []spec.DBSpec, m *Metrics) {
	t.Helper()
	orch := dump.New(&dump.Params{
		PG:          pg,
		Logger:      slog.New(slog.DiscardHandler),
		Metrics:     m,
		DumpDir:     dumpDir,
		Specs:       specs,
		DumpTimeout: 30 * time.Second,
		Concurrency: 2,
		Keep:        1,
	})
	orch.Run(ctx)
}

// series reads every sample on reg, keyed name{label values joined by ","}.
func series(t *testing.T, reg *measure.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather(t.Context())
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	out := make(map[string]float64)
	for _, f := range families {
		for _, s := range f.Samples {
			vals := make([]string, 0, len(s.Labels))
			for _, l := range s.Labels {
				vals = append(vals, l.Value)
			}
			out[f.Name+"{"+strings.Join(vals, ",")+"}"] = s.Value
		}
	}
	return out
}

func key(name string, labels ...string) string {
	return metricsPrefix + "_" + name + "{" + strings.Join(labels, ",") + "}"
}

func checkSeries(t *testing.T, got, want map[string]float64) {
	t.Helper()
	for k, v := range want {
		g, ok := got[k]
		switch {
		case !ok:
			t.Errorf("%s is not on the page", k)
		case g != v:
			t.Errorf("%s = %v, want %v", k, g, v)
		}
	}
}

// A cycle in which one database fails sets that database's last-result gauge
// to 0 and leaves the others at 1, counts each result under its own reason,
// and records the cycle's time and its failed verdict.
func TestOneFailingDatabaseLeavesTheOthersOK(t *testing.T) {
	specs := spec.Parse("h1:5432:app:u down:5432:app:u h2:5433:billing:u")
	dumpDir := t.TempDir()
	reg, m := NewRegistry(dumpDir, specs, &Boot{}, slog.New(slog.DiscardHandler))
	before := time.Now()

	runCycle(t.Context(), t, dumpDir, specs, m)

	got := series(t, reg)
	checkSeries(t, got, map[string]float64{
		key("dump_ok", "h1_5432", "app"):                        1,
		key("dump_ok", "down_5432", "app"):                      0,
		key("dump_ok", "h2_5433", "billing"):                    1,
		key("dumps_total", "h1_5432", "app", "ok"):              1,
		key("dumps_total", "down_5432", "app", "connect_error"): 1,
		key("dumps_total", "down_5432", "app", "ok"):            0,
		key("dumps_total", "h2_5433", "billing", "ok"):          1,
		key("dump_bytes", "h1_5432", "app"):                     float64(len(fakeDump)),
		key("last_cycle_ok", ""):                                0,
	})
	if v, ok := got[key("dump_bytes", "down_5432", "app")]; ok {
		t.Errorf("dump_bytes for a database that never dumped = %v, want no sample", v)
	}
	if at := got[key("last_cycle_timestamp_seconds", "")]; at < float64(before.Unix()) {
		t.Errorf("last_cycle_timestamp_seconds = %v, want the cycle's end, at or after %d", at, before.Unix())
	}
	if _, ok := got[key("dump_duration_seconds", "down_5432", "app")]; !ok {
		t.Error("dump_duration_seconds has no series for the failed database")
	}

	runCycle(t.Context(), t, t.TempDir(), specs[:1], m)
	if got := series(t, reg)[key("last_cycle_ok", "")]; got != 1 {
		t.Errorf("last_cycle_ok after a fully successful cycle = %v, want 1", got)
	}
}

// A DB_SPECS entry that repeats an earlier one fails the cycle, so its
// database reads 0 for as long as the cycle reports failed, whatever order
// the two results arrive in.
func TestADuplicateEntryKeepsItsDatabaseFailed(t *testing.T) {
	specs := spec.Parse("h1:5432:app:u h1:5432:app:u")
	dumpDir := t.TempDir()
	reg, m := NewRegistry(dumpDir, specs, &Boot{}, slog.New(slog.DiscardHandler))

	runCycle(t.Context(), t, dumpDir, specs, m)

	checkSeries(t, series(t, reg), map[string]float64{
		key("dump_ok", "h1_5432", "app"):                  0,
		key("dumps_total", "h1_5432", "app", "ok"):        1,
		key("dumps_total", "h1_5432", "app", "duplicate"): 1,
		key("dump_bytes", "h1_5432", "app"):               float64(len(fakeDump)),
	})
}

// Every configured entry has its series before any cycle: each result counted
// at 0, and its last result read from the last-run record, so a restart
// neither fires a failure for every database nor resolves a failure the
// record still holds. No dump has been measured, so there is no size or
// duration to serve.
func TestEverySeriesIsSeededBeforeTheFirstCycle(t *testing.T) {
	specs := spec.Parse("h1:5432:app:u not-a-spec")
	last := time.Date(2026, 11, 1, 2, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		rec    scheduler.RunRecord
		known  bool
		wantOK float64
	}{
		{name: "no_record", wantOK: 1},
		{name: "successful_record", rec: scheduler.RunRecord{Time: last, OK: true}, known: true, wantOK: 1},
		{name: "failed_record", rec: scheduler.RunRecord{Time: last, OK: false}, known: true, wantOK: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, _ := NewRegistry(t.TempDir(), specs, &Boot{Last: tc.rec, Known: tc.known}, slog.New(slog.DiscardHandler))
			got := series(t, reg)
			for _, db := range []struct{ server, name string }{{"h1_5432", "app"}, {"<invalid>", "<invalid>"}} {
				for _, r := range dump.Reasons() {
					checkSeries(t, got, map[string]float64{key("dumps_total", db.server, db.name, string(r)): 0})
				}
				checkSeries(t, got, map[string]float64{key("dump_ok", db.server, db.name): tc.wantOK})
				for _, name := range []string{"dump_bytes", "dump_duration_seconds"} {
					if v, ok := got[key(name, db.server, db.name)]; ok {
						t.Errorf("%s for %s before any dump = %v, want no sample", name, db.name, v)
					}
				}
			}
			wantTime, wantCycleOK := 0.0, 0.0
			if tc.known {
				wantTime = float64(last.Unix())
				if tc.rec.OK {
					wantCycleOK = 1
				}
			}
			checkSeries(t, got, map[string]float64{
				key("last_cycle_timestamp_seconds", ""): wantTime,
				key("last_cycle_ok", ""):                wantCycleOK,
			})
		})
	}
}

// An operator who pastes a .pgpass row into DB_SPECS gets an invalid entry
// whose raw text holds the password. The page labels it <invalid>, both when
// seeded at start and after a cycle counts it, and never serves the raw text.
func TestAPastedPgpassRowNeverReachesThePage(t *testing.T) {
	const marker = "pw-marker-7f3a"
	specs := spec.Parse("h1:5432:app:u db.example:5432:app:backup:" + marker)
	dumpDir := t.TempDir()
	reg, m := NewRegistry(dumpDir, specs, &Boot{}, slog.New(slog.DiscardHandler))
	page := func() string {
		t.Helper()
		rec := httptest.NewRecorder()
		reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return rec.Body.String()
	}
	if strings.Contains(page(), marker) {
		t.Error("the page at start carries the pasted password marker")
	}
	runCycle(t.Context(), t, dumpDir, specs, m)
	got := page()
	if strings.Contains(got, marker) {
		t.Error("the page after a cycle carries the pasted password marker")
	}
	if !strings.Contains(got, `db="<invalid>"`) {
		t.Error(`the page has no db="<invalid>" series for the invalid entry`)
	}
}

// A malformed entry whose earlier field holds a canary is labelled by the
// fixed invalid-entry identity, at start and after a cycle, never by a field
// parsed before its refusal.
func TestAMalformedEntryNeverLabelsAnEarlierField(t *testing.T) {
	const canary = "pgadcanary"
	specs := spec.Parse("h1:5432:app:u " + canary + ":notaport:app:u h1:5432:" + canary + ":-u")
	dumpDir := t.TempDir()
	reg, m := NewRegistry(dumpDir, specs, &Boot{}, slog.New(slog.DiscardHandler))
	page := func() string {
		t.Helper()
		rec := httptest.NewRecorder()
		reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return rec.Body.String()
	}
	if strings.Contains(page(), canary) {
		t.Error("the page at start carries a malformed entry's field")
	}
	runCycle(t.Context(), t, dumpDir, specs, m)
	got := page()
	if strings.Contains(got, canary) {
		t.Error("the page after a cycle carries a malformed entry's field")
	}
	checkSeries(t, series(t, reg), map[string]float64{key("dumps_total", "<invalid>", "<invalid>", "invalid"): 2})
}

// A cycle shutdown cut short counts its results but leaves every gauge as the
// previous cycle set it, as it leaves the health verdict and the last-run
// record.
func TestACycleCutShortCountsButSetsNoVerdict(t *testing.T) {
	specs := spec.Parse("h1:5432:app:u")
	reg, m := NewRegistry(t.TempDir(), specs, &Boot{}, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	runCycle(ctx, t, t.TempDir(), specs, m)

	checkSeries(t, series(t, reg), map[string]float64{
		key("dumps_total", "h1_5432", "app", "skipped"): 1,
		key("dump_ok", "h1_5432", "app"):                1,
		key("last_cycle_timestamp_seconds", ""):         0,
	})
}

// The size of the latest verified dump holds between cycles, through a failed
// cycle that keeps the previous dump and through a restart, and the result
// counters only grow while the process runs.
func TestDumpSizeHoldsAndCountsOnlyGrow(t *testing.T) {
	specs := spec.Parse("h1:5432:app:u")
	dumpDir := t.TempDir()
	reg, m := NewRegistry(dumpDir, specs, &Boot{}, slog.New(slog.DiscardHandler))
	size := float64(len(fakeDump))

	runCycle(t.Context(), t, dumpDir, specs, m)
	got := series(t, reg)
	checkSeries(t, got, map[string]float64{
		key("dump_bytes", "h1_5432", "app"):        size,
		key("dumps_total", "h1_5432", "app", "ok"): 1,
	})
	if _, ok := got[key("dump_duration_seconds", "h1_5432", "app")]; !ok {
		t.Error("dump_duration_seconds has no series after the first dump")
	}
	if got := series(t, reg)[key("dump_bytes", "h1_5432", "app")]; got != size {
		t.Errorf("dump_bytes at a later scrape = %v, want the held %v", got, size)
	}

	runCycleWith(t.Context(), t, downPG{}, dumpDir, specs, m)
	checkSeries(t, series(t, reg), map[string]float64{
		key("dump_ok", "h1_5432", "app"):                      0,
		key("dump_bytes", "h1_5432", "app"):                   size,
		key("dumps_total", "h1_5432", "app", "ok"):            1,
		key("dumps_total", "h1_5432", "app", "connect_error"): 1,
	})

	runCycle(t.Context(), t, dumpDir, specs, m)
	checkSeries(t, series(t, reg), map[string]float64{
		key("dumps_total", "h1_5432", "app", "ok"):            2,
		key("dumps_total", "h1_5432", "app", "connect_error"): 1,
	})

	restarted, _ := NewRegistry(dumpDir, specs, &Boot{Last: scheduler.RunRecord{Time: time.Now(), OK: true}, Known: true}, slog.New(slog.DiscardHandler))
	got = series(t, restarted)
	checkSeries(t, got, map[string]float64{key("dump_bytes", "h1_5432", "app"): size})
	if v, ok := got[key("dump_duration_seconds", "h1_5432", "app")]; ok {
		t.Errorf("dump_duration_seconds after a restart = %v, want no sample until the next attempt", v)
	}
}

// The cycle deadline at start counts the gap from the last success on record,
// or from the start when the record shows none or is dated after the start, as
// the timer counts it, and reads 0 with the built-in timer off.
func TestCycleDeadlineAtStart(t *testing.T) {
	specs := spec.Parse("h1:5432:app:u")
	start := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	last := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)
	const gap = 49 * time.Hour
	cases := []struct {
		name string
		boot Boot
		want time.Time
	}{
		{name: "no_record", boot: Boot{Start: start, Gap: gap}, want: start.Add(gap)},
		{name: "successful_record", boot: Boot{Last: scheduler.RunRecord{Time: last, OK: true}, Known: true, Start: start, Gap: gap}, want: last.Add(gap)},
		{name: "failed_record", boot: Boot{Last: scheduler.RunRecord{Time: last}, Known: true, Start: start, Gap: gap}, want: start.Add(gap)},
		{name: "record_dated_ahead", boot: Boot{Last: scheduler.RunRecord{Time: start.Add(72 * time.Hour), OK: true}, Known: true, Start: start, Gap: gap}, want: start.Add(gap)},
		{name: "timer_off", boot: Boot{Last: scheduler.RunRecord{Time: last, OK: true}, Known: true, Start: start}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, _ := NewRegistry(t.TempDir(), specs, &tc.boot, slog.New(slog.DiscardHandler))
			want := 0.0
			if !tc.want.IsZero() {
				want = float64(tc.want.Unix())
			}
			checkSeries(t, series(t, reg), map[string]float64{key("cycle_deadline_timestamp_seconds", ""): want})
		})
	}
}

// A fully successful cycle moves the deadline to its end plus the gap; a
// failed cycle leaves it, so a timer whose cycles keep failing crosses it.
func TestCycleDeadlineMovesOnlyOnASuccess(t *testing.T) {
	const gap = 49 * time.Hour
	start := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	bootDeadline := float64(start.Add(gap).Unix())
	dumpDir := t.TempDir()
	good := spec.Parse("h1:5432:app:u")
	failed := spec.Parse("h1:5432:app:u down:5432:app:u")
	reg, m := NewRegistry(dumpDir, failed, &Boot{Start: start, Gap: gap}, slog.New(slog.DiscardHandler))

	runCycle(t.Context(), t, dumpDir, failed, m)
	if got := series(t, reg)[key("cycle_deadline_timestamp_seconds", "")]; got != bootDeadline {
		t.Errorf("deadline after a failed cycle = %v, want the start's %v", got, bootDeadline)
	}

	before := time.Now()
	runCycle(t.Context(), t, dumpDir, good, m)
	after := time.Now()
	got := series(t, reg)[key("cycle_deadline_timestamp_seconds", "")]
	if lo, hi := float64(before.Add(gap).Unix()), float64(after.Add(gap).Unix()+1); got < lo || got > hi {
		t.Errorf("deadline after a successful cycle = %v, want the cycle's end plus %s, in [%v, %v]", got, gap, lo, hi)
	}
}

// With the built-in timer off a successful cycle leaves the deadline at 0, the
// value the stall rule reads as "an outside scheduler runs the cycles".
func TestCycleDeadlineStaysZeroWithTheTimerOff(t *testing.T) {
	specs := spec.Parse("h1:5432:app:u")
	reg, m := NewRegistry(t.TempDir(), specs, &Boot{Start: time.Now()}, slog.New(slog.DiscardHandler))

	runCycle(t.Context(), t, t.TempDir(), specs, m)

	checkSeries(t, series(t, reg), map[string]float64{
		key("last_cycle_ok", ""):                    1,
		key("cycle_deadline_timestamp_seconds", ""): 0,
	})
}

// The page carries build_info at 1 with the running version, so a rule or a
// dashboard can join on it.
func TestBuildInfoServesTheVersionAtOne(t *testing.T) {
	reg, _ := NewRegistry(t.TempDir(), nil, &Boot{Version: "v9.8.7-dev.6"}, slog.New(slog.DiscardHandler))

	families, err := reg.Gather(t.Context())
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var samples []measure.Sample
	for _, f := range families {
		if f.Name == metricsPrefix+"_build_info" {
			samples = f.Samples
		}
	}
	checkSeries(t, series(t, reg), map[string]float64{key("build_info", "v9.8.7-dev.6"): 1})
	if len(samples) != 1 {
		t.Errorf("build_info has %d samples, want 1", len(samples))
	}
}

// DB_SPECS is read at start, so a database removed from it leaves the page at
// the restart that applies the change: no family carries it any more.
func TestADatabaseRemovedFromDBSpecsHasNoSeries(t *testing.T) {
	dumpDir := t.TempDir()
	before := spec.Parse("h1:5432:app:u h1:5432:gone:u")
	_, m := NewRegistry(dumpDir, before, &Boot{}, slog.New(slog.DiscardHandler))
	runCycle(t.Context(), t, dumpDir, before, m)

	after := spec.Parse("h1:5432:app:u")
	reg, m := NewRegistry(dumpDir, after, &Boot{Last: scheduler.RunRecord{Time: time.Now(), OK: true}, Known: true}, slog.New(slog.DiscardHandler))
	runCycle(t.Context(), t, dumpDir, after, m)

	got := series(t, reg)
	for k := range got {
		if strings.Contains(k, "gone") {
			t.Errorf("%s is on the page after gone left DB_SPECS", k)
		}
	}
	checkSeries(t, got, map[string]float64{key("dump_ok", "h1_5432", "app"): 1})
	if _, ok := got[key("newest_dump_timestamp_seconds", "h1_5432", "app")]; !ok {
		t.Error("newest_dump_timestamp_seconds has no series for app, which is still configured and dumped")
	}
}

// writeDump creates a dump file under dumpDir/server holding content, with
// modification time at.
func writeDump(t *testing.T, dumpDir, server, name, content string, at time.Time) {
	t.Helper()
	dir := filepath.Join(dumpDir, server)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// The newest verified dump's time and size are read from the files when
// Prometheus scrapes: with DUMP_KEEP above 1 the timestamped dump whose name
// sorts last, whatever its file time, else the stable name, and the other kind
// only while the mode's own is missing; never another database's file, a
// staging temp, an operator's renamed copy or a dump-named symlink, however
// new. A database with no dump, or only a renamed copy or a bare symlink, has
// no sample. A database's files differ in length, so the size names the file.
func TestScrapeReadsTheNewestDumpFromTheFiles(t *testing.T) {
	dumpDir := t.TempDir()
	stable := time.Date(2026, 11, 3, 2, 0, 0, 0, time.UTC)
	older := time.Date(2026, 11, 4, 2, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)
	ahead := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) // written while the clock ran ahead
	type file struct {
		at      time.Time
		content string
	}
	files := map[string]file{
		"app.dump":                    {stable, "app-stable"},
		"keep.dump":                   {stable, "keep-stable-from-before-retention"},
		"keep.20261104T020000Z.dump":  {older, "keep-older-retained"},
		"keep.20261105T020000Z.dump":  {newer, "keep-newest-retained-dump"},
		"keep2.dump":                  {newer.Add(time.Hour), "another-database-dump-file"},
		".atomicfile-1.tmp":           {newer.Add(2 * time.Hour), "a-staging-temp-not-yet-verified"},
		"keep.before-upgrade.dump":    {newer.Add(3 * time.Hour), "an-operator-copy-newer-than-the-dumps"},
		"copied.before-upgrade.dump":  {newer, "an-operator-copy-alone"},
		"flip.20261104T020000Z.dump":  {older, "flip-older-retained"},
		"flip.dump":                   {newer, "flip-stable-written-after-a-switch-to-one"},
		"ahead.dump":                  {ahead, "ahead-stable-dated-in-2030"},
		"ahead.20261105T020000Z.dump": {newer, "ahead-retained"},
		"back.20300101T000000Z.dump":  {ahead, "back-named-and-dated-ahead"},
		"back.20300101T000001Z.dump":  {newer, "back-named-after-it-once-the-clock-was-set"},
	}
	for name, f := range files {
		writeDump(t, dumpDir, "h1_5432", name, f.content, f.at)
	}
	for _, link := range []string{"keep.20261106T020000Z.dump", "linked.dump"} {
		if err := os.Symlink("keep.before-upgrade.dump", filepath.Join(dumpDir, "h1_5432", link)); err != nil {
			t.Fatal(err)
		}
	}
	specs := spec.Parse("h1:5432:app:u h1:5432:keep:u h1:5432:never:u h1:5432:copied:u h1:5432:linked:u " +
		"h1:5432:flip:u h1:5432:ahead:u h1:5432:back:u")
	for _, tc := range []struct {
		want map[string]string // database: the file its series read
		name string
		keep int
	}{
		{name: "timestamped", keep: 7, want: map[string]string{
			"app": "app.dump", "keep": "keep.20261105T020000Z.dump", "flip": "flip.20261104T020000Z.dump",
			"ahead": "ahead.20261105T020000Z.dump", "back": "back.20300101T000001Z.dump",
		}},
		{name: "stable", keep: 1, want: map[string]string{
			"app": "app.dump", "keep": "keep.dump", "flip": "flip.dump", "ahead": "ahead.dump",
			"back": "back.20300101T000001Z.dump",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, _ := NewRegistry(dumpDir, specs, &Boot{Keep: tc.keep}, slog.New(slog.DiscardHandler))
			got := series(t, reg)
			want := map[string]float64{}
			for db, name := range tc.want {
				want[key("newest_dump_timestamp_seconds", "h1_5432", db)] = float64(files[name].at.Unix())
				want[key("dump_bytes", "h1_5432", db)] = float64(len(files[name].content))
			}
			checkSeries(t, got, want)
			for _, name := range []string{"newest_dump_timestamp_seconds", "dump_bytes"} {
				for _, db := range []string{"never", "copied", "linked"} {
					if v, ok := got[key(name, "h1_5432", db)]; ok {
						t.Errorf("%s for %s, which has no dump = %v, want no sample", name, db, v)
					}
				}
			}
			if free := got[key("dump_dir_free_bytes", "")]; free <= 0 {
				t.Errorf("dump_dir_free_bytes = %v, want the free space of the temp dir's filesystem", free)
			}
		})
	}
}

// breakFolder makes server's folder under dumpDir unreadable by putting a
// file in its place.
func breakFolder(t *testing.T, dumpDir, server string) {
	t.Helper()
	dir := filepath.Join(dumpDir, server)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A scrape whose read of DUMP_DIR fails serves the previous scrape's
// newest-dump, size and free-space series again, so they do not vanish on
// a read that told it nothing. A gone DUMP_DIR reads as no dump in every
// server folder, so it must not drop the series either.
func TestAGoneDumpDirKeepsThePreviousScrape(t *testing.T) {
	dumpDir := filepath.Join(t.TempDir(), "dumps")
	at := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)
	writeDump(t, dumpDir, "h1_5432", "app.dump", fakeDump, at)
	reg, _ := NewRegistry(dumpDir, spec.Parse("h1:5432:app:u"), &Boot{}, slog.New(slog.DiscardHandler))
	freeKey := key("dump_dir_free_bytes", "")
	free, ok := series(t, reg)[freeKey]
	if !ok {
		t.Fatalf("%s is not on the page before the read fails", freeKey)
	}

	if err := os.RemoveAll(dumpDir); err != nil {
		t.Fatal(err)
	}

	checkSeries(t, series(t, reg), map[string]float64{
		key("newest_dump_timestamp_seconds", "h1_5432", "app"): float64(at.Unix()),
		key("dump_bytes", "h1_5432", "app"):                    float64(len(fakeDump)),
		freeKey:                                                free,
	})
}

// A database whose server folder cannot be read keeps its previous newest-dump
// and size values, while a database on another server shows its new dump and
// the free space is still served.
func TestAnUnreadableFolderKeepsOnlyItsDatabase(t *testing.T) {
	dumpDir := t.TempDir()
	old := time.Date(2026, 11, 4, 2, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)
	const newDump = "billing-newer-dump"
	writeDump(t, dumpDir, "h1_5432", "app.dump", fakeDump, old)
	writeDump(t, dumpDir, "h2_5433", "billing.dump", fakeDump, old)
	reg, _ := NewRegistry(dumpDir, spec.Parse("h1:5432:app:u h2:5433:billing:u"), &Boot{}, slog.New(slog.DiscardHandler))
	series(t, reg)

	breakFolder(t, dumpDir, "h1_5432")
	writeDump(t, dumpDir, "h2_5433", "billing.dump", newDump, newer)

	got := series(t, reg)
	checkSeries(t, got, map[string]float64{
		key("newest_dump_timestamp_seconds", "h1_5432", "app"):     float64(old.Unix()),
		key("dump_bytes", "h1_5432", "app"):                        float64(len(fakeDump)),
		key("newest_dump_timestamp_seconds", "h2_5433", "billing"): float64(newer.Unix()),
		key("dump_bytes", "h2_5433", "billing"):                    float64(len(newDump)),
	})
	if free := got[key("dump_dir_free_bytes", "")]; free <= 0 {
		t.Errorf("dump_dir_free_bytes = %v, want the free space of the temp dir's filesystem", free)
	}
}

// A database whose folder reads fine but holds no dump yet has no sample,
// even while another database's folder read fails.
func TestNoDumpYetStaysAbsentBesideAFailedRead(t *testing.T) {
	dumpDir := t.TempDir()
	at := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)
	writeDump(t, dumpDir, "h1_5432", "app.dump", fakeDump, at)
	if err := os.MkdirAll(filepath.Join(dumpDir, "h2_5433"), 0o700); err != nil {
		t.Fatal(err)
	}
	reg, _ := NewRegistry(dumpDir, spec.Parse("h1:5432:app:u h2:5433:billing:u"), &Boot{}, slog.New(slog.DiscardHandler))
	series(t, reg)

	breakFolder(t, dumpDir, "h1_5432")

	got := series(t, reg)
	checkSeries(t, got, map[string]float64{
		key("newest_dump_timestamp_seconds", "h1_5432", "app"): float64(at.Unix()),
	})
	for _, name := range []string{"newest_dump_timestamp_seconds", "dump_bytes"} {
		if v, ok := got[key(name, "h2_5433", "billing")]; ok {
			t.Errorf("%s for a database with no dump = %v, want no sample", name, v)
		}
	}
}

// A database's folder read failing logs one WARN naming the database and the
// failure's class, never the path; further failing scrapes log nothing more,
// and the first read that works again logs one INFO.
func TestAFailedFolderReadLogsItsStartAndEnd(t *testing.T) {
	dumpDir := t.TempDir()
	at := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)
	writeDump(t, dumpDir, "h1_5432", "app.dump", fakeDump, at)
	var logs strings.Builder
	reg, _ := NewRegistry(dumpDir, spec.Parse("h1:5432:app:u"), &Boot{}, slog.New(slog.NewTextHandler(&logs, nil)))
	lines := func() []string {
		t.Helper()
		series(t, reg)
		out := strings.Split(strings.TrimSpace(logs.String()), "\n")
		logs.Reset()
		if out[0] == "" {
			return nil
		}
		return out
	}
	if got := lines(); got != nil {
		t.Fatalf("a good read logged %q", got)
	}

	breakFolder(t, dumpDir, "h1_5432")

	got := lines()
	const fields = `setting=DUMP_DIR server=h1_5432 db=app`
	wantWarn := `level=WARN msg="cannot read a database's dump folder" ` +
		fields + ` reason="a part of the path is not a folder"`
	if len(got) != 1 || !strings.Contains(got[0], wantWarn) {
		t.Errorf("the first failed read logged %q, want one line holding %q", got, wantWarn)
	}
	if strings.Contains(strings.Join(got, "\n"), dumpDir) {
		t.Errorf("the failed read's log %q carries the DUMP_DIR path", got)
	}
	if got := lines(); got != nil {
		t.Errorf("a second failed read logged %q, want nothing", got)
	}

	if err := os.Remove(filepath.Join(dumpDir, "h1_5432")); err != nil {
		t.Fatal(err)
	}
	writeDump(t, dumpDir, "h1_5432", "app.dump", fakeDump, at)

	got = lines()
	wantInfo := `level=INFO msg="database dump folder readable again" ` + fields
	if len(got) != 1 || !strings.HasSuffix(got[0], wantInfo) {
		t.Errorf("the recovered read logged %q, want one line ending %q", got, wantInfo)
	}
}

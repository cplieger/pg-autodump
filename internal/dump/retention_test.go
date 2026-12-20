package dump

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// nextDumpName gives keep<=1 the stable name and keep>1 the start's second,
// or one second after the latest of the database's timestamped names when that
// is dated at or after the start, with ahead set only when it is dated after.
// An entry of any type holding such a name counts, so the new name never meets
// it; other databases' and operators' names do not. A name outside the years
// 0000 to 9999 and a folder it cannot list give no name.
func TestNextDumpName(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 6, 13, 22, 30, 5, 400, time.UTC)
	future := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name, want string
		kept       []string // a name ending in "/" is a folder
		keep       int
		ahead      int64
		err        error
		start      time.Time // start when zero
		missing    bool      // the folder does not exist
	}{
		{name: "keep_one_stable", keep: 1, kept: []string{"app.20300101T000000Z.dump"}, want: "app.dump"},
		{name: "keep_zero_stable", keep: 0, want: "app.dump"},
		{name: "empty_folder_start", keep: 3, want: "app.20260613T223005Z.dump"},
		{name: "others_ignored", keep: 3, want: "app.20260613T223005Z.dump", kept: []string{
			"app.20260613T223004Z.dump", "app.dump", "other.20300101T000000Z.dump",
			"app.20300101T000000.1Z.dump", "app.before-upgrade.dump",
		}},
		{name: "same_second_next", keep: 3, kept: []string{"app.20260613T223005Z.dump"}, want: "app.20260613T223006Z.dump"},
		{
			name: "clock_behind_next", keep: 3, kept: []string{"app.20260101T000000Z.dump", "app.20300101T000000Z.dump"},
			want: "app.20300101T000001Z.dump", ahead: future.Unix() - start.Unix(),
		},
		{
			name: "occupied_name_skipped", keep: 3, kept: []string{"app.20300101T000000Z.dump", "app.20300101T000001Z.dump/"},
			want: "app.20300101T000002Z.dump", ahead: future.Unix() + 1 - start.Unix(),
		},
		{
			name: "ahead_beyond_a_duration", keep: 3, kept: []string{"app.25000101T000000Z.dump"}, want: "app.25000101T000001Z.dump",
			ahead: time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC).Unix() - start.Unix(),
		},
		{name: "last_second_none", keep: 3, kept: []string{"app.99991231T235959Z.dump"}, err: errNoDumpName},
		{name: "start_past_9999_none", keep: 3, start: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), err: errNoDumpName},
		{name: "start_before_0000_none", keep: 3, start: time.Date(-1, 12, 31, 0, 0, 0, 0, time.UTC), err: errNoDumpName},
		{name: "unlistable_none", keep: 3, missing: true, err: os.ErrNotExist},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, n := range tt.kept {
				if folder, ok := strings.CutSuffix(n, "/"); ok {
					if err := os.Mkdir(filepath.Join(dir, folder), 0o700); err != nil {
						t.Fatal(err)
					}
					continue
				}
				writeFile(t, filepath.Join(dir, n))
			}
			if tt.missing {
				dir = filepath.Join(dir, "gone")
			}
			at := start
			if !tt.start.IsZero() {
				at = tt.start
			}
			got, ahead, err := nextDumpName(dir, "app", tt.keep, at)
			if got != tt.want || ahead != tt.ahead || !errors.Is(err, tt.err) || (tt.err == nil) != (err == nil) {
				t.Errorf("nextDumpName = %q, %d, %v; want %q, %d, %v", got, ahead, err, tt.want, tt.ahead, tt.err)
			}
		})
	}
}

// keepOrchestrator dumps database app on server h:5432 into dumpDir with keep
// copies, its clock read from *now.
func keepOrchestrator(dumpDir string, keep int, now *time.Time) (*Orchestrator, *capture.Recorder) {
	log, rec := capture.New()
	return New(&Params{
		PG: &fakePG{}, Logger: log, Now: func() time.Time { return *now }, DumpDir: dumpDir,
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: keep,
	}), rec
}

// dirNames lists dir's entries by name.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	return got
}

// requireClockBehind fails t unless rec holds exactly one
// "dump.retention.clock_behind" record, at WARN, with exactly the attrs want.
func requireClockBehind(t *testing.T, rec *capture.Recorder, want map[string]slog.Value) {
	t.Helper()
	var found []slog.Record
	for _, r := range rec.Records() {
		if r.Message == "dump.retention.clock_behind" {
			found = append(found, r)
		}
	}
	if len(found) != 1 || found[0].Level != slog.LevelWarn {
		t.Fatalf("records %q, want one WARN dump.retention.clock_behind", rec.Messages())
	}
	got := map[string]slog.Value{}
	found[0].Attrs(func(a slog.Attr) bool { got[a.Key] = a.Value; return true })
	if n := found[0].NumAttrs(); n != len(want) {
		t.Errorf("%d attrs %v, want exactly %v, each once", n, got, want)
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || !g.Equal(w) {
			t.Errorf("attr %s = %v, want %v", k, g, w)
		}
	}
}

// After the clock goes back past the kept dumps, each run names its dump one
// second after the newest kept one, logs one WARN with the setting, the
// server, the database and how many seconds the newest kept name is dated
// after the run's start, and keeps its dump, so the stale copies age out in
// the order they were written, across a restart too.
func TestRunKeepsItsDumpAfterTheClockGoesBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	server := filepath.Join(dir, "h_5432")
	if err := os.Mkdir(server, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"app.20300101T000000Z.dump", "app.20300102T000000Z.dump"} {
		writeFile(t, filepath.Join(server, n))
	}
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	for run := 1; run <= 2; run++ { // a new orchestrator each time, as after a restart
		orch, rec := keepOrchestrator(dir, 2, &now)
		if res := orch.Run(deadlineCtx(t)); len(res) != 1 || res[0].Reason != ReasonOK {
			t.Fatalf("run %d = %+v, want one ok dump", run, res)
		}
		ahead := time.Date(2030, 1, 2, 0, 0, run-1, 0, time.UTC).Unix() - now.Unix()
		requireClockBehind(t, rec, map[string]slog.Value{
			"setting": slog.StringValue("DUMP_DIR"), "server": slog.StringValue("h_5432"),
			"db": slog.StringValue("app"), "ahead_s": slog.Int64Value(ahead),
		})
		now = now.Add(24 * time.Hour)
	}
	if got, want := dirNames(t, server), []string{"app.20300102T000001Z.dump", "app.20300102T000002Z.dump"}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q: both runs' dumps, the stale copies pruned", got, want)
	}
}

// Two runs in one second keep two dumps, the second named one second later,
// with no clock warning.
func TestRunNamesTwoDumpsInOneSecondApart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	orch, rec := keepOrchestrator(dir, 3, &now)
	for run := 1; run <= 2; run++ {
		if res := orch.Run(deadlineCtx(t)); len(res) != 1 || res[0].Reason != ReasonOK {
			t.Fatalf("run %d = %+v, want one ok dump", run, res)
		}
	}
	if got, want := dirNames(t, filepath.Join(dir, "h_5432")), []string{"app.20260615T000000Z.dump", "app.20260615T000001Z.dump"}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q", got, want)
	}
	if n := rec.CountExact(clockBehindMsg); n != 0 {
		t.Errorf("logged %q %d times for two runs in one second, want none", clockBehindMsg, n)
	}
}

// A kept dump dated at the end of year 9999 leaves no later name: the run
// fails as other with the year-limit text, and the folder stays as it was.
func TestRunRefusesADumpWithNoLaterName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	server := filepath.Join(dir, "h_5432")
	if err := os.Mkdir(server, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(server, "app.99991231T235959Z.dump"))
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	orch, _ := keepOrchestrator(dir, 2, &now)
	const want = "DUMP_DIR: the next dump name would be dated outside the years 0000 to 9999 " +
		"that the name format holds; this database was not dumped and its dumps are untouched"
	if res := orch.Run(deadlineCtx(t)); len(res) != 1 || res[0].Reason != reasonOther || res[0].Detail != want {
		t.Fatalf("run = %+v, want one other result with the year-limit text", res)
	}
	if got, want := dirNames(t, server), []string{"app.99991231T235959Z.dump"}; !slices.Equal(got, want) {
		t.Errorf("folder holds %q, want %q", got, want)
	}
}

// A server folder dumpName cannot list gives no name and its own text, which
// names the setting and the folder.
func TestDumpNameTellsAnUnlistableFolder(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	orch, _ := keepOrchestrator(t.TempDir(), 2, &now)
	name, detail := orch.dumpName(filepath.Join(t.TempDir(), "gone"), "h_5432", "app", now)
	const want = "DUMP_DIR: cannot list the server folder h_5432 (it does not exist); this database was not dumped"
	if name != "" || detail != want {
		t.Errorf("dumpName = %q, %q; want no name and %q", name, detail, want)
	}
}

// A prune whose published dump is not in the folder, as when the folder was
// swapped after the write, removes nothing and says so.
func TestPruneOldDumpsPrunesNothingWithoutThePublishedDump(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, n := range []string{"app.20260101T000000Z.dump", "app.20260102T000000Z.dump", "app.20260103T000000Z.dump"} {
		writeFile(t, filepath.Join(dir, n))
	}
	if removed, err := pruneOldDumps(dir, "app", 1, "app.20260104T000000Z.dump"); !errors.Is(err, os.ErrNotExist) || removed != 0 {
		t.Fatalf("pruneOldDumps = %d, %v; want 0 and the missing dump named", removed, err)
	}
	if got := dirNames(t, dir); len(got) != 3 {
		t.Errorf("folder holds %q, want all three dumps", got)
	}
}

// The dump just published is kept even when its name sorts first, beside the
// newest keep-1 others.
func TestPruneOldDumpsKeepsTheDumpJustPublished(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, n := range []string{"app.20260101T000000Z.dump", "app.20260102T000000Z.dump", "app.20260103T000000Z.dump"} {
		writeFile(t, filepath.Join(dir, n))
	}
	if removed, err := pruneOldDumps(dir, "app", 2, "app.20260101T000000Z.dump"); err != nil || removed != 1 {
		t.Fatalf("pruneOldDumps = %d, %v; want 1 removed", removed, err)
	}
	if got, want := dirNames(t, dir), []string{"app.20260101T000000Z.dump", "app.20260103T000000Z.dump"}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q", got, want)
	}
}

func TestPruneOldDumps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stamps := []string{
		"app.20260101T000000Z.dump",
		"app.20260102T000000Z.dump",
		"app.20260103T000000Z.dump",
		"app.20260104T000000Z.dump",
		"app.20260105T000000Z.dump",
	}
	for _, s := range stamps {
		write(s)
	}
	// Decoys that must never be touched: a bare stable file, a prefix-colliding db, and an unrelated file.
	write("app.dump")
	write("appdata.20260101T000000Z.dump")
	write("notes.txt")

	removed, err := pruneOldDumps(dir, "app", 2, "app.20260105T000000Z.dump")
	if err != nil {
		t.Fatalf("pruneOldDumps: %v", err)
	}
	if removed != 3 {
		t.Fatalf("removed = %d, want 3", removed)
	}

	mustExist := []string{
		"app.20260104T000000Z.dump",
		"app.20260105T000000Z.dump",
		"app.dump",
		"appdata.20260101T000000Z.dump",
		"notes.txt",
	}
	for _, n := range mustExist {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("expected %q to survive prune: %v", n, err)
		}
	}
	mustBeGone := []string{
		"app.20260101T000000Z.dump",
		"app.20260102T000000Z.dump",
		"app.20260103T000000Z.dump",
	}
	for _, n := range mustBeGone {
		if _, err := os.Stat(filepath.Join(dir, n)); !os.IsNotExist(err) {
			t.Errorf("expected %q to be pruned, stat err = %v", n, err)
		}
	}
}

func TestPruneOldDumpsNoopWhenUnderLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, s := range []string{"app.20260101T000000Z.dump", "app.20260102T000000Z.dump"} {
		if err := os.WriteFile(filepath.Join(dir, s), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := pruneOldDumps(dir, "app", 3, "app.20260102T000000Z.dump")
	if err != nil {
		t.Fatalf("pruneOldDumps: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0 (under limit)", removed)
	}
}

func TestPruneOldDumpsSkipsDirectories(t *testing.T) {
	dir := t.TempDir()
	// A directory with a dump's name is not a regular file, so prune skips it.
	matchingDir := filepath.Join(dir, "app.20260101T000000Z.dump")
	if err := os.Mkdir(matchingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"app.20260104T000000Z.dump", "app.20260105T000000Z.dump"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := pruneOldDumps(dir, "app", 1, "app.20260105T000000Z.dump")
	if err != nil {
		t.Fatalf("pruneOldDumps: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (only the oldest file is pruned; the matching directory is skipped)", removed)
	}
	if _, statErr := os.Stat(matchingDir); statErr != nil {
		t.Fatalf("a directory matching the dump pattern was removed by prune: %v", statErr)
	}
}

// Only a regular file named "<dbname>.<ts>.dump", with ts exactly as
// dumpTimeFormat writes it, counts as a retained copy: an empty or partial
// timestamp, a fractional second time.Parse accepts, an operator's own name
// and a dump-named symlink are never counted or pruned.
func TestPruneOldDumpsCountsOnlyTheNamesARunWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files := []string{
		"app..dump",
		"app.000-before-upgrade.dump",
		"app.20260101T000000.dump",
		"app.20260102T000000.1Z.dump",
		"app.20260103T000000Z.dump",
		"app.20260104T000000Z.dump",
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "app.20260105T000000Z.dump")
	if err := os.Symlink(filepath.Join(dir, "app.20260104T000000Z.dump"), link); err != nil {
		t.Fatal(err)
	}

	removed, err := pruneOldDumps(dir, "app", 2, "app.20260104T000000Z.dump")
	if err != nil {
		t.Fatalf("pruneOldDumps: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0 (the two real copies are within keep=2; a name without a dump timestamp or a symlink must not count)", removed)
	}
	for _, f := range files {
		if _, statErr := os.Stat(filepath.Join(dir, f)); statErr != nil {
			t.Errorf("expected %q to survive prune: %v", f, statErr)
		}
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the dump-named symlink did not survive prune as a symlink: %v", err)
	}
}

func TestPruneOldDumpsReadDirError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-dir")
	removed, err := pruneOldDumps(missing, "app", 2, "app.20260101T000000Z.dump")
	if err == nil {
		t.Fatal("pruneOldDumps(missing dir) err = nil, want a ReadDir error")
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0 when the directory cannot be read", removed)
	}
}

func TestPruneOldDumpsRemoveError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write-permission bits, so os.Remove never returns EACCES")
	}
	dir := t.TempDir()
	for _, f := range []string{
		"app.20260101T000000Z.dump",
		"app.20260102T000000Z.dump",
		"app.20260103T000000Z.dump",
	} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Read-only dir: os.Remove fails EACCES for a non-root process.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // t.TempDir cleanup must recurse

	removed, err := pruneOldDumps(dir, "app", 1, "app.20260103T000000Z.dump")
	if err == nil {
		t.Fatal("pruneOldDumps on a read-only dir err = nil, want a remove error")
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0 when every remove fails", removed)
	}
}

// NewestDump ranks a database's dumps by file time, with a file dated after
// now below every file dated at or before it, whichever sorts first. A file
// dated exactly now is not ahead, with only files dated ahead the newest of
// them wins, and a tie goes to the name that sorts last.
func TestNewestDumpRanksFilesDatedAheadLast(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	const first, second = "app.20260101T000000Z.dump", "app.20260102T000000Z.dump"
	tests := []struct {
		times      map[string]time.Time // file name: its modification time
		name, want string
	}{
		{name: "ahead_sorts_first", times: map[string]time.Time{first: now.Add(time.Hour), second: now.Add(-time.Hour)}, want: second},
		{name: "ahead_sorts_last", times: map[string]time.Time{first: now.Add(-time.Hour), second: now.Add(time.Hour)}, want: first},
		{name: "dated_now", times: map[string]time.Time{first: now.Add(-time.Hour), "app.dump": now}, want: "app.dump"},
		{name: "all_ahead", times: map[string]time.Time{first: now.Add(2 * time.Hour), second: now.Add(time.Hour)}, want: first},
		{name: "tie", times: map[string]time.Time{first: now.Add(-time.Hour), second: now.Add(-time.Hour)}, want: second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dumpDir := t.TempDir()
			server := filepath.Join(dumpDir, "h_5432")
			if err := os.Mkdir(server, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, at := range tt.times {
				path := filepath.Join(server, name)
				if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, at, at); err != nil {
					t.Fatal(err)
				}
			}
			info, found, err := NewestDump(dumpDir, &spec.DBSpec{Host: "h", Port: 5432, DBName: "app"}, now)
			if err != nil || !found || info.Name() != tt.want {
				t.Errorf("NewestDump = %v, %v, %v; want %s", info, found, err, tt.want)
			}
		})
	}
}

package dump

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// reachOrchestrator builds an orchestrator over dir and specs whose log lands
// in the returned recorder and whose cycle verdicts land on the returned
// Status.
func reachOrchestrator(t *testing.T, dir string, specs []spec.DBSpec) (*Orchestrator, *capture.Recorder, *health.Status) {
	t.Helper()
	log, rec := capture.New()
	st := health.NewStatus(health.WithLogger(log))
	return New(&Params{
		PG:          &fakePG{},
		Logger:      log,
		Now:         fixedNow(),
		Health:      st,
		DumpDir:     dir,
		Specs:       specs,
		DumpTimeout: 30 * time.Second,
		Concurrency: 2,
		Keep:        1,
	}), rec, st
}

// requireReachWarnings checks the cycle's reach warnings, as "<server>[/<db>]:
// <reach>" in any order, and that no line of the log names dir.
func requireReachWarnings(t *testing.T, rec *capture.Recorder, dir string, want ...string) {
	t.Helper()
	var got []string
	for _, r := range rec.Records() {
		if r.Message != reachWideMsg {
			continue
		}
		attrs := map[string]string{}
		r.Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.String(); return true })
		where := attrs["server"]
		if db, ok := attrs["db"]; ok {
			where += "/" + db
		}
		if attrs["setting"] != "DUMP_DIR" {
			t.Errorf("reach warning for %s has setting=%q, want DUMP_DIR", where, attrs["setting"])
		}
		got = append(got, where+": "+attrs["reach"])
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("reach warnings = %q, want %q; log: %q", got, want, rec.Messages())
	}
	for _, r := range rec.Records() {
		r.Attrs(func(a slog.Attr) bool {
			if strings.Contains(a.Value.String(), dir) {
				t.Errorf("%q line attr %s=%q names DUMP_DIR's value", r.Message, a.Key, a.Value)
			}
			return true
		})
	}
}

// A dump path's reach is a standing state: one warning when it starts or
// changes, one info line with its duration when only the owner reaches the
// path again, and nothing while it stands, so a reach the operator chose
// logs once, not once per cycle.
func TestReachNotesLogsAReachWhenItStartsChangesAndEnds(t *testing.T) {
	log, rec := capture.New()
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	n := reachNotes{log: log, now: func() time.Time { return now }, wide: make(map[dumpPath]wideReach)}
	folder, file := dumpPath{server: "h_5432"}, dumpPath{server: "h_5432", db: "app"}
	user := func(kind filesafe.ReachKind, more filesafe.PrincipalClass) *filesafe.Reach {
		return &filesafe.Reach{Kind: kind, Principals: filesafe.PrincipalNamedUser | more}
	}

	n.note(folder, nil)
	n.note(folder, user(filesafe.ReachDir, 0))
	n.note(folder, user(filesafe.ReachDir, 0))
	n.note(file, user(filesafe.ReachFile, 0))
	now = now.Add(time.Hour)
	n.note(folder, user(filesafe.ReachDir, filesafe.PrincipalEveryone))
	now = now.Add(time.Hour)
	n.note(folder, nil)
	n.note(folder, nil)

	want := []string{reachWideMsg, reachWideMsg, reachWideMsg, reachOwnerMsg}
	if got := rec.Messages(); !slices.Equal(got, want) {
		t.Fatalf("messages = %q, want %q", got, want)
	}
	wantReach := []string{"directory reachable by named user", "file reachable by named user", "directory reachable by named user, everyone"}
	if got := rec.AttrValuesExact(reachWideMsg, "reach"); !slices.Equal(got, wantReach) {
		t.Errorf("reach = %q, want %q", got, wantReach)
	}
	if got := rec.AttrValuesExact(reachWideMsg, "db"); !slices.Equal(got, []string{"app"}) {
		t.Errorf("db = %q, want only the dump file's line to name its database", got)
	}
	if got := rec.AttrValuesExact(reachOwnerMsg, "duration"); !slices.Equal(got, []string{"2h0m0s"}) {
		t.Errorf("duration = %q, want 2h0m0s, from the first warning", got)
	}
}

// A database's warning covers every dump it keeps: the reach each older dump
// still has stands until that dump is pruned, whatever the newest dump's.
func TestRunReportsTheReachOfEveryKeptDump(t *testing.T) {
	dir := t.TempDir()
	server := filepath.Join(dir, "h_5432")
	if err := os.Mkdir(server, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]os.FileMode{"app.20200101T000000Z.dump": 0o640, "app.20200102T000000Z.dump": 0o604} {
		path := filepath.Join(server, name)
		if err := os.WriteFile(path, []byte("x"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil { // WriteFile applies umask; force the wide mode explicitly
			t.Fatal(err)
		}
	}
	log, rec := capture.New()
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	orch := New(&Params{
		PG: &fakePG{}, Logger: log, Now: func() time.Time { return now }, DumpDir: dir,
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: 3,
	})

	for range 3 { // keeps both 2020 dumps, prunes the first, then the second
		orch.Run(deadlineCtx(t))
		now = now.Add(24 * time.Hour)
	}

	var got []string
	for _, r := range rec.Records() {
		if r.Message == reachWideMsg || r.Message == reachOwnerMsg {
			got = append(got, r.Message)
		}
	}
	if want := []string{reachWideMsg, reachWideMsg, reachOwnerMsg}; !slices.Equal(got, want) {
		t.Fatalf("reach lines = %q, want %q; log: %q", got, want, rec.Messages())
	}
	// The mode's bits where the filesystem has no list, its classes where the
	// list carries the mode, as OpenZFS's NFSv4 list does.
	reach := rec.AttrValuesExact(reachWideMsg, "reach")
	both := []string{"file reachable by group bits, other bits", "file reachable by owning group, everyone"}
	other := []string{"file reachable by other bits", "file reachable by everyone"}
	if len(reach) != 2 || !slices.Contains(both, reach[0]) || !slices.Contains(other, reach[1]) {
		t.Errorf("reach = %q, want both 2020 dumps' classes, then the second's alone", reach)
	}
	if d, _ := rec.AttrValueExact(reachOwnerMsg, "duration"); d != "48h0m0s" {
		t.Errorf("owner-only line duration = %q, want 48h0m0s, from the first warning", d)
	}
}

// The reach report reads only the database's kept dumps, the regular files
// named "<db>.dump" or "<db>.<ts>.dump": an operator's renamed copy, a
// fractional-second name, another database's dump, a dump-named symlink and a
// bare name held by a symlink or a folder widen nothing, however wide, while a
// wide kept dump, bare or timestamped, does.
func TestKeptDumpsReachReadsOnlyTheKeptDumps(t *testing.T) {
	const published = "app.20200104T000000Z.dump"
	folder := func() string {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, published))
		return dir
	}
	wide := func(dir, name string) {
		t.Helper()
		path := filepath.Join(dir, name)
		writeFile(t, path)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	dir := folder()
	for _, name := range []string{"app.before-upgrade.dump", "app.20200101T000000.1Z.dump", "other.20200101T000000Z.dump"} {
		wide(dir, name)
	}
	for _, link := range []string{"app.20200102T000000Z.dump", "app.dump"} {
		if err := os.Symlink(filepath.Join(dir, "app.before-upgrade.dump"), filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if got := keptDumpsReach(dir, "app", published, nil); got != nil {
		t.Errorf("keptDumpsReach with only other entries wide = %v, want nil", got)
	}

	dir = folder()
	if err := os.Mkdir(filepath.Join(dir, "app.dump"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := keptDumpsReach(dir, "app", published, nil); got != nil {
		t.Errorf("keptDumpsReach beside a folder named app.dump = %v, want nil", got)
	}

	for _, kept := range []string{"app.dump", "app.20200103T000000Z.dump"} {
		dir = folder()
		wide(dir, kept)
		if got := keptDumpsReach(dir, "app", published, nil); got == nil {
			t.Errorf("keptDumpsReach with a wide %s = nil, want its reach", kept)
		}
	}
}

// The dump just written counts with the verdict its write reported, which a
// re-read cannot give (a mode the filesystem declined), and a kept dump
// another user owns counts as unproven, never as the container user's alone.
func TestKeptDumpsReachTrustsTheWriteAndRefusesAnotherOwner(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "app.dump"))
	unproven := &filesafe.Reach{Kind: filesafe.ReachUnproven}

	if got := keptDumpsReach(dir, "app", "app.dump", unproven); got == nil || *got != *unproven {
		t.Errorf("keptDumpsReach(the write reported unproven) = %v, want unproven", got)
	}
	if got := keptDumpsReach(dir, "app", "app.dump", nil); got != nil {
		t.Errorf("keptDumpsReach(an owner-only write) = %v, want nil", got)
	}
	if os.Geteuid() != 0 {
		t.Skip("only root can give a kept dump another owner")
	}
	foreign := filepath.Join(dir, "app.20200101T000000Z.dump")
	writeFile(t, foreign)
	if err := os.Chown(foreign, 4242, 4242); err != nil {
		t.Fatal(err)
	}
	if got := keptDumpsReach(dir, "app", "app.dump", nil); got == nil || got.Kind != filesafe.ReachUnproven {
		t.Errorf("keptDumpsReach(another user's kept dump) = %v, want unproven", got)
	}
}

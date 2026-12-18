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

// A database's warning covers every dump it keeps: a reach an older dump still
// has stands until that dump is pruned, whatever the newest dump's.
func TestRunReportsTheReachOfEveryKeptDump(t *testing.T) {
	dir := t.TempDir()
	server := filepath.Join(dir, "h_5432")
	if err := os.Mkdir(server, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(server, "app.20200101T000000Z.dump")
	if err := os.WriteFile(old, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(old, 0o640); err != nil { // WriteFile applies umask; force the wide mode explicitly
		t.Fatal(err)
	}
	log, rec := capture.New()
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	orch := New(&Params{
		PG: &fakePG{}, Logger: log, Now: func() time.Time { return now }, DumpDir: dir,
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: 2,
	})

	orch.Run(deadlineCtx(t)) // keeps the 2020 dump beside the new one
	now = now.Add(24 * time.Hour)
	orch.Run(deadlineCtx(t)) // prunes it

	var got []string
	for _, m := range rec.Messages() {
		if m == reachWideMsg || m == reachOwnerMsg {
			got = append(got, m)
		}
	}
	if want := []string{reachWideMsg, reachOwnerMsg}; !slices.Equal(got, want) {
		t.Fatalf("reach lines = %q, want %q; log: %q", got, want, rec.Messages())
	}
	reach, _ := rec.AttrValueExact(reachWideMsg, "reach")
	if reach != "file reachable by group bits" && reach != "file reachable by owning group" {
		t.Errorf("reach = %q, want the 2020 dump's group", reach)
	}
	if db, _ := rec.AttrValueExact(reachOwnerMsg, "db"); db != "app" {
		t.Errorf("owner-only line db = %q, want app", db)
	}
	if d, _ := rec.AttrValueExact(reachOwnerMsg, "duration"); d != "24h0m0s" {
		t.Errorf("owner-only line duration = %q, want 24h0m0s", d)
	}
}

package dump

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// foreignUID owns the files these tests plant as another user's; no test runs
// as it.
const foreignUID = 4242

// loggedOrchestrator builds an orchestrator over dir and specs whose log lands
// in the returned recorder and whose cycle verdicts land on the returned
// Status.
func loggedOrchestrator(t *testing.T, dir string, specs []spec.DBSpec) (*Orchestrator, *capture.Recorder, *health.Status) {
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

// testRoot opens dir as a root that closes when t ends.
func testRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

// goneRoot is a root on a folder removed after the open, so every listing
// through it fails with fs.ErrNotExist.
func goneRoot(t *testing.T) *os.Root {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "gone")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := testRoot(t, dir)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	return root
}

// plantForeign writes path as a file foreignUID owns, skipping t unless it
// runs as root, which alone can give a file away.
func plantForeign(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("only root can give a file to another user")
	}
	writeFile(t, path)
	if err := os.Lchown(path, foreignUID, foreignUID); err != nil {
		t.Fatal(err)
	}
}

// requireNoWarnings fails t when rec holds a record at WARN or above, or one
// whose attributes name dir, the DUMP_DIR value.
func requireNoWarnings(t *testing.T, rec *capture.Recorder, dir string) {
	t.Helper()
	for _, r := range rec.Records() {
		if r.Level >= slog.LevelWarn {
			t.Errorf("logged %q at %v, want no warning", r.Message, r.Level)
		}
		r.Attrs(func(a slog.Attr) bool {
			if strings.Contains(a.Value.String(), dir) {
				t.Errorf("%q line attr %s=%q names DUMP_DIR's value", r.Message, a.Key, a.Value)
			}
			return true
		})
	}
}

// openDumpDir refuses a symbolic link to a folder, a regular file and a
// missing path, each by its own error, and opens a folder.
func TestOpenDumpDir(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	folder := filepath.Join(base, "dumps")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(folder, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	writeFile(t, file)
	tests := []struct {
		name, path string
		want       error
	}{
		{name: "folder", path: folder},
		{name: "folder_trailing_separator", path: folder + "/"},
		{name: "link", path: link, want: filesafe.ErrSymlinkTarget},
		{name: "link_trailing_separator", path: link + "/", want: filesafe.ErrSymlinkTarget},
		{name: "file", path: file, want: filesafe.ErrNotDirectory},
		{name: "missing", path: filepath.Join(base, "missing"), want: fs.ErrNotExist},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, err := openDumpDir(tt.path)
			if root != nil {
				_ = root.Close()
			}
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("openDumpDir(%s) = %v, want %v", tt.name, err, tt.want)
			}
			if (err == nil) != (root != nil) {
				t.Errorf("openDumpDir(%s) root = %v beside err %v, want a root exactly when it succeeds", tt.name, root, err)
			}
		})
	}
}

// A folder put in DUMP_DIR's place between the check and the open is refused
// as a race, so a cycle never works in a folder it did not check.
func TestOpenDumpDirRefusesAFolderSwappedIn(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dumps")
	other := filepath.Join(base, "other")
	for _, d := range []string{dir, other} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	defer func(orig func(string) (*os.Root, error)) { openRoot = orig }(openRoot)
	openRoot = func(name string) (*os.Root, error) {
		if err := os.Rename(dir, filepath.Join(base, "checked")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(other, dir); err != nil {
			t.Fatal(err)
		}
		return os.OpenRoot(name)
	}

	root, err := openDumpDir(dir)
	if root != nil {
		_ = root.Close()
	}
	if !errors.Is(err, filesafe.ErrRaced) || root != nil {
		t.Errorf("openDumpDir(swapped) = %v, %v; want no root and ErrRaced", root, err)
	}
	if got := FSFailure(err); got != "it changed while it was opened" {
		t.Errorf("FSFailure = %q, want the race phrase", got)
	}
}

// A DUMP_DIR gone between the check and the open is a swap, never a
// confirmed absence, so a scrape keeps its samples.
func TestOpenDumpDirReadsAVanishedFolderAsASwap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dumps")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	defer func(orig func(string) (*os.Root, error)) { openRoot = orig }(openRoot)
	openRoot = func(name string) (*os.Root, error) {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		return os.OpenRoot(name)
	}

	root, err := openDumpDir(dir)
	if root != nil {
		_ = root.Close()
	}
	if !errors.Is(err, filesafe.ErrRaced) || absent(err) {
		t.Errorf("openDumpDir(vanished) = %v; want ErrRaced, not an absence", err)
	}
}

// Retention counts by the staged dump's uid, not the process's: with the
// container uid set to one no file has, a run still prunes the dumps its own
// writes produce, and the metrics still find them. This runs as any user.
func TestRunPrunesByTheStagedFilesUID(t *testing.T) {
	defer func(orig uint32) { containerUID = orig }(containerUID)
	containerUID++
	dir := t.TempDir()
	server := filepath.Join(dir, "h_5432")
	if err := os.Mkdir(server, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"app.20260101T000000Z.dump", "app.20260102T000000Z.dump"} {
		writeFile(t, filepath.Join(server, n))
	}
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	orch, _ := keepOrchestrator(dir, 2, &now)

	if res := orch.Run(deadlineCtx(t)); len(res) != 1 || res[0].Reason != ReasonOK {
		t.Fatalf("run = %+v, want one ok dump", res)
	}
	if got, want := dirNames(t, server), []string{"app.20260102T000000Z.dump", "app.20260615T000000Z.dump"}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q", got, want)
	}
	if _, found, err := NewestDump(dir, &spec.DBSpec{Host: "h", Port: 5432, DBName: "app"}, now.Add(time.Hour)); !found || err != nil {
		t.Errorf("NewestDump = %v, %v; want the dumps found whoever owns them", found, err)
	}
}

// A DUMP_DIR that is a symbolic link fails every database with mkdir_failed
// before anything is written, and the folder it points at stays empty.
func TestRunRefusesALinkAtDumpDir(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "dumps")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(target, ".atomicfile-1.tmp")) // an orphan the cycle must not reach

	res := orchestratorFor(t, link, 1, []spec.DBSpec{
		{Host: "h1", Port: 5432, DBName: "app", User: "u"},
		{Host: "h2", Port: 5432, DBName: "app", User: "u"},
	}).Run(deadlineCtx(t))

	const want = "DUMP_DIR: cannot set up the dump folder (it is a symbolic link); this database was not dumped"
	for i, r := range res {
		if r.Reason != reasonMkdirFailed || r.Detail != want {
			t.Errorf("spec[%d] = %q, %q; want mkdir_failed, %q", i, r.Reason, r.Detail, want)
		}
	}
	if got := dirNames(t, target); !slices.Equal(got, []string{".atomicfile-1.tmp"}) {
		t.Errorf("the link's target holds %q, want only the untouched temp", got)
	}
}

// A server folder that is a symbolic link fails that database with
// mkdir_failed and leaves the link's target untouched; the others dump.
func TestRunRefusesALinkAtAServerFolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, "h1_5432")); err != nil {
		t.Fatal(err)
	}

	res := orchestratorFor(t, dir, 1, []spec.DBSpec{
		{Host: "h1", Port: 5432, DBName: "app", User: "u"},
		{Host: "h2", Port: 5432, DBName: "app", User: "u"},
	}).Run(deadlineCtx(t))

	const want = "DUMP_DIR: cannot set up the server folder h1_5432 (it is a symbolic link); this database was not dumped"
	if res[0].Reason != reasonMkdirFailed || res[0].Detail != want {
		t.Errorf("spec[0] = %q, %q; want mkdir_failed, %q", res[0].Reason, res[0].Detail, want)
	}
	if res[1].Reason != ReasonOK {
		t.Errorf("spec[1] reason = %q, want ok (detail %q)", res[1].Reason, res[1].Detail)
	}
	if got := dirNames(t, target); len(got) != 0 {
		t.Errorf("the link's target holds %q, want nothing", got)
	}
}

// A server folder another user owns is the operator's to give: the dump lands
// in it, and nothing is logged about it.
func TestRunDumpsIntoAServerFolderAnotherUserOwns(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 {
		t.Skip("only root can give a folder to another user and still write in it")
	}
	dir := t.TempDir()
	server := filepath.Join(dir, "h1_5432")
	if err := os.Mkdir(server, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(server, foreignUID, foreignUID); err != nil {
		t.Fatal(err)
	}
	orch, rec, _ := loggedOrchestrator(t, dir, []spec.DBSpec{{Host: "h1", Port: 5432, DBName: "app", User: "u"}})

	res := orch.Run(deadlineCtx(t))

	if res[0].Reason != ReasonOK {
		t.Fatalf("reason = %q, want ok (detail %q)", res[0].Reason, res[0].Detail)
	}
	if _, err := os.Lstat(filepath.Join(server, "app.dump")); err != nil {
		t.Errorf("the dump did not land in the folder: %v", err)
	}
	requireNoWarnings(t, rec, dir)
}

// A server folder pg-autodump creates asks for 0700, and one it finds keeps
// its mode: who besides the owner reaches the operator's backup folder is the
// operator's call, so neither is reported.
func TestRunLeavesServerFolderModesAsFoundAndReportsNoReach(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	found := filepath.Join(dir, "h1_5432")
	if err := os.Mkdir(found, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(found, 0o750); err != nil { // Mkdir applies umask; force the wide mode explicitly
		t.Fatal(err)
	}
	orch, rec, _ := loggedOrchestrator(t, dir, []spec.DBSpec{
		{Host: "h1", Port: 5432, DBName: "app", User: "u"},
		{Host: "h2", Port: 5432, DBName: "app", User: "u"},
	})

	res := orch.Run(deadlineCtx(t))

	for i, r := range res {
		if r.Reason != ReasonOK {
			t.Errorf("spec[%d] reason = %q, want ok (detail %q)", i, r.Reason, r.Detail)
		}
	}
	requireMode(t, found, 0o750)
	if fi, err := os.Lstat(filepath.Join(dir, "h2_5432")); err != nil || fi.Mode().Perm()&^0o700 != 0 {
		t.Errorf("created server folder = %v, %v; want no access beyond the owner's 0700", fi, err)
	}
	requireNoWarnings(t, rec, dir)
}

// Two workers dumping into one new server folder both use it: the one that
// loses the create race takes the folder the winner made.
func TestRunSharesANewServerFolderBetweenWorkers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	res := orchestratorFor(t, dir, 1, []spec.DBSpec{
		{Host: "h", Port: 5432, DBName: "a", User: "u"},
		{Host: "h", Port: 5432, DBName: "b", User: "u"},
	}).Run(deadlineCtx(t))
	for i, r := range res {
		if r.Reason != ReasonOK {
			t.Errorf("spec[%d] reason = %q, want ok (detail %q)", i, r.Reason, r.Detail)
		}
	}
	if got, want := dirNames(t, filepath.Join(dir, "h_5432")), []string{"a.dump", "b.dump"}; !slices.Equal(got, want) {
		t.Errorf("server folder holds %q, want %q", got, want)
	}
}

// Retention never counts, prunes or names after another user's file under one
// of the database's names: a planted far-future name neither stops the dump
// nor logs the clock warning, and planted older names are left alone.
func TestRunIgnoresAnotherUsersDumpNames(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	server := filepath.Join(dir, "h_5432")
	if err := os.Mkdir(server, 0o700); err != nil {
		t.Fatal(err)
	}
	planted := []string{"app.20200101T000000Z.dump", "app.20200102T000000Z.dump", "app.99991231T235959Z.dump"}
	for _, n := range planted {
		plantForeign(t, filepath.Join(server, n))
	}
	writeFile(t, filepath.Join(server, "app.20260101T000000Z.dump"))
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	orch, rec := keepOrchestrator(dir, 2, &now)

	if res := orch.Run(deadlineCtx(t)); len(res) != 1 || res[0].Reason != ReasonOK {
		t.Fatalf("run = %+v, want one ok dump", res)
	}

	want := append(slices.Clone(planted), "app.20260101T000000Z.dump", "app.20260615T000000Z.dump")
	slices.Sort(want)
	if got := dirNames(t, server); !slices.Equal(got, want) {
		t.Errorf("folder holds %q, want %q: the planted names untouched, the own dumps within keep", got, want)
	}
	if n := rec.CountExact(clockBehindMsg); n != 0 {
		t.Errorf("logged %q %d times for another user's names, want none", clockBehindMsg, n)
	}
}

// The newest-dump read refuses a symbolic link at DUMP_DIR or at the server
// folder, and reads a missing one as no dump yet.
func TestNewestDumpRefusesLinks(t *testing.T) {
	t.Parallel()
	s := &spec.DBSpec{Host: "h", Port: 5432, DBName: "app"}
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	target := t.TempDir()
	writeFile(t, filepath.Join(target, "app.dump"))

	dumpDir := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dumpDir, "h_5432")); err != nil {
		t.Fatal(err)
	}
	if _, found, err := NewestDump(dumpDir, s, now); found || !errors.Is(err, filesafe.ErrSymlinkTarget) {
		t.Errorf("NewestDump(linked server folder) = %v, %v; want ErrSymlinkTarget", found, err)
	}
	realDir := t.TempDir() // a real server folder with a dump, behind a linked DUMP_DIR
	if err := os.Mkdir(filepath.Join(realDir, "h_5432"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(realDir, "h_5432", "app.dump"))
	linkDir := filepath.Join(t.TempDir(), "dumps")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, found, err := NewestDump(linkDir, s, now); found || !errors.Is(err, filesafe.ErrSymlinkTarget) {
		t.Errorf("NewestDump(linked DUMP_DIR) = %v, %v; want ErrSymlinkTarget", found, err)
	}
	for name, dir := range map[string]string{"dump_dir": filepath.Join(t.TempDir(), "gone"), "server_folder": t.TempDir()} {
		if _, found, err := NewestDump(dir, s, now); found || err != nil {
			t.Errorf("NewestDump(missing %s) = %v, %v; want no dump and no error", name, found, err)
		}
	}
}

// A DUMP_DIR that is a symbolic link is not swept: the start-up reclaim logs
// why and leaves the link's target alone.
func TestReclaimOrphansRefusesALinkedDumpDir(t *testing.T) {
	t.Parallel()
	target := t.TempDir()
	orphan := filepath.Join(target, ".atomicfile-1.tmp")
	writeFile(t, orphan)
	link := filepath.Join(t.TempDir(), "dumps")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	log, rec := capture.New()

	ReclaimOrphans(t.Context(), link, nil, log)

	if got, _ := rec.AttrValueExact("stale temp cleanup failed", "reason"); got != "it is a symbolic link" {
		t.Errorf("reason = %q, want %q; log %q", got, "it is a symbolic link", rec.Messages())
	}
	if _, err := os.Lstat(orphan); err != nil {
		t.Errorf("the link's target lost its temp: %v", err)
	}
}

// A configured server folder that is a symbolic link is never swept: the
// sweep logs why and leaves the link's target alone.
func TestReclaimOrphansRefusesALinkedServerFolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := t.TempDir()
	orphan := filepath.Join(target, ".atomicfile-1.tmp")
	writeFile(t, orphan)
	if err := os.Symlink(target, filepath.Join(dir, "h_5432")); err != nil {
		t.Fatal(err)
	}
	log, rec := capture.New()

	ReclaimOrphans(t.Context(), dir, []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}}, log)

	if _, err := os.Lstat(orphan); err != nil {
		t.Errorf("the link's target lost its temp: %v", err)
	}
	if got, _ := rec.AttrValueExact("stale temp cleanup failed", "reason"); got != "it is a symbolic link" {
		t.Errorf("reason = %q, want %q; log %q", got, "it is a symbolic link", rec.Messages())
	}
}

// CreateDumpDir creates a missing DUMP_DIR, and refuses a dangling symbolic
// link as a link without creating anything through it.
func TestCreateDumpDir(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dir := filepath.Join(base, "parent", "dumps")
	root, err := CreateDumpDir(dir)
	if err != nil {
		t.Fatalf("CreateDumpDir(missing) = %v, want the folder made and opened", err)
	}
	_ = root.Close()
	requireMode(t, dir, 0o700)
	target := filepath.Join(base, "target")
	link := filepath.Join(base, "dangling")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if root, err := CreateDumpDir(link); root != nil || !errors.Is(err, filesafe.ErrSymlinkTarget) {
		t.Errorf("CreateDumpDir(dangling link) = %v, %v; want ErrSymlinkTarget", root, err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Errorf("the dangling link's target: stat err = %v, want nothing created", err)
	}
}

// keptDumps counts only the files of the uid it is given: with a uid no file
// has, none of the container user's dumps counts. This runs as any user.
func TestKeptDumpsCountsOnlyTheOwnersFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, n := range []string{"app.20260101T000000Z.dump", "app.20300101T000000Z.dump"} {
		writeFile(t, filepath.Join(dir, n))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	own := keptDumps(entries, "app", now, containerUID)
	if !slices.Equal(own.counted, []string{"app.20260101T000000Z.dump"}) || !slices.Equal(own.ahead, []string{"app.20300101T000000Z.dump"}) {
		t.Errorf("keptDumps(the container uid) = %+v, want one counted and one ahead", own)
	}
	if other := keptDumps(entries, "app", now, containerUID+1); len(other.counted)+len(other.ahead) != 0 {
		t.Errorf("keptDumps(another uid) = %+v, want nothing", other)
	}
}

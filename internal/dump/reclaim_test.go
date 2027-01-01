package dump

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/pg-autodump/internal/spec"
)

const reclaimedMsg = "reclaimed stale temp files"

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// cancelAtFirstCheck cancels its context right after its first Err call, so
// a stop lands after the sweep's own check, at the walk's first one.
type cancelAtFirstCheck struct {
	context.Context
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelAtFirstCheck) Err() error {
	err := c.Context.Err()
	c.once.Do(c.cancel)
	return err
}

// serverMark is a file the sweep tests plant in a server folder, so a fake
// walk knows which folder it was given.
const serverMark = "server-mark"

// sweepsAs replaces every folder's walk with walk, told whether the folder
// is the one holding serverMark.
func sweepsAs(t *testing.T, walk func(server bool) (filesafe.SweepResult, error)) {
	t.Helper()
	real := cleanupStaleTemps
	t.Cleanup(func() { cleanupStaleTemps = real })
	cleanupStaleTemps = func(_ context.Context, root *os.Root, _ time.Duration, _ ...filesafe.SweepOption) (filesafe.SweepResult, error) {
		_, err := root.Stat(serverMark)
		return walk(err == nil)
	}
}

// A stop before the sweep opens nothing, and one during a walk ends it; neither
// is logged as a cleanup failure.
func TestReclaimOrphansStopsQuietlyAtAStop(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "dbhost_5432")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	rootTemp, subTemp := filepath.Join(dir, ".atomicfile-123.tmp"), filepath.Join(sub, ".atomicfile-456.tmp")
	writeFile(t, rootTemp)
	writeFile(t, subTemp)

	t.Run("a stop before the sweep", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		logger, rec := capture.New()
		ReclaimOrphans(ctx, dir, reclaimSpecs, logger)
		if msgs := rec.Messages(); len(msgs) != 0 {
			t.Errorf("logged %v, want nothing", msgs)
		}
		for _, p := range []string{rootTemp, subTemp} {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("%s: %v, want it left for the next sweep", p, err)
			}
		}
	})

	t.Run("a stop with a refused DUMP_DIR", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		logger, rec := capture.New()
		ReclaimOrphans(ctx, link, reclaimSpecs, logger)
		if msgs := rec.Messages(); len(msgs) != 0 {
			t.Errorf("logged %v, want nothing", msgs)
		}
	})

	t.Run("a stop with a refused server folder", func(t *testing.T) {
		held := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(held, "dbhost_5432")); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		logger, rec := capture.New()
		reclaimOrphans(ctx, testRoot(t, held), reclaimSpecs, logger)
		if msgs := rec.Messages(); len(msgs) != 0 {
			t.Errorf("logged %v, want nothing", msgs)
		}
	})

	t.Run("a stop at the walk's first check", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = &cancelAtFirstCheck{Context: ctx, cancel: cancel}
		walked := false
		real := cleanupStaleTemps
		t.Cleanup(func() { cleanupStaleTemps = real })
		cleanupStaleTemps = func(ctx context.Context, root *os.Root, maxAge time.Duration, opts ...filesafe.SweepOption) (filesafe.SweepResult, error) {
			walked = true
			return real(ctx, root, maxAge, opts...)
		}
		logger, rec := capture.New()
		var sw sweep
		sw.dir(ctx, testRoot(t, dir), "")
		sw.report(ctx, logger)
		if !walked {
			t.Fatal("the walk never started, so this case checks nothing")
		}
		if _, err := os.Stat(rootTemp); err != nil {
			t.Fatalf("%s: %v, want the stopped walk to leave it, so this case checks nothing", rootTemp, err)
		}
		if msgs := rec.Messages(); len(msgs) != 0 {
			t.Errorf("logged %v, want no cleanup failure for a stop", msgs)
		}
	})
}

// A sweep logs once, after its walks: a stop that lands as the DUMP_DIR open
// fails, after a folder's failure, or as a walk leaves temps it could not
// remove, drops every warning the sweep collected and keeps the count it
// removed at INFO; a live sweep logs each failed folder, the count it removed
// and the count it could not, in that order.
func TestASweepStopDropsItsWarnings(t *testing.T) {
	walkFailed := fmt.Errorf("walk: %w", fs.ErrPermission)
	const (
		cleanupFailed = "stale temp cleanup failed"
		accumulating  = "stale temp files could not be reclaimed; orphans are accumulating under the dump dir"
	)
	for _, tc := range []struct {
		run   func(t *testing.T, ctx context.Context, stop func(), logger *slog.Logger)
		name  string
		live  []string
		count string // the removed count logged, "" for none
	}{
		{name: "the DUMP_DIR open at start-up", run: func(t *testing.T, ctx context.Context, stop func(), logger *slog.Logger) {
			real := openRoot
			t.Cleanup(func() { openRoot = real })
			openRoot = func(string) (*os.Root, error) {
				stop()
				return nil, fs.ErrPermission
			}
			ReclaimOrphans(ctx, t.TempDir(), reclaimSpecs, logger)
		}, live: []string{cleanupFailed}},
		{name: "a server folder's walk after a removal and a root walk failure", run: func(t *testing.T, ctx context.Context, stop func(), logger *slog.Logger) {
			held := t.TempDir()
			if err := os.Mkdir(filepath.Join(held, "dbhost_5432"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(held, "dbhost_5432", serverMark))
			reached := false
			sweepsAs(t, func(server bool) (filesafe.SweepResult, error) {
				if !server {
					return filesafe.SweepResult{Removed: 1}, walkFailed
				}
				reached = true
				stop()
				return filesafe.SweepResult{}, walkFailed
			})
			reclaimOrphans(ctx, testRoot(t, held), reclaimSpecs, logger)
			if !reached {
				t.Fatal("the server folder's walk never ran, so this case checks nothing")
			}
		}, live: []string{cleanupFailed, cleanupFailed, reclaimedMsg}, count: "1"},
		{name: "temps a walk could not remove", run: func(t *testing.T, ctx context.Context, stop func(), logger *slog.Logger) {
			sweepsAs(t, func(bool) (filesafe.SweepResult, error) {
				stop()
				return filesafe.SweepResult{Removed: 2, Failed: 1}, nil
			})
			reclaimOrphans(ctx, testRoot(t, t.TempDir()), nil, logger)
		}, live: []string{reclaimedMsg, accumulating}, count: "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, rec := capture.New()
			tc.run(t, t.Context(), func() {}, logger)
			if got := rec.Messages(); !slices.Equal(got, tc.live) {
				t.Errorf("live sweep logged %q, want %q", got, tc.live)
			}
			warns := len(tc.live)
			if tc.count != "" {
				warns--
			}
			if n := rec.CountLevel(slog.LevelWarn, ""); n != warns {
				t.Errorf("live sweep logged %d WARN records, want %d", n, warns)
			}
			if got, _ := rec.AttrValue(reclaimedMsg, "count"); got != tc.count {
				t.Errorf("live sweep removed count = %q, want %q", got, tc.count)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			logger, rec = capture.New()
			tc.run(t, ctx, cancel, logger)
			want := []string{}
			if tc.count != "" {
				want = []string{reclaimedMsg}
			}
			if got := rec.Messages(); !slices.Equal(got, want) || rec.CountLevel(slog.LevelWarn, "") != 0 || rec.CountLevel(slog.LevelInfo, reclaimedMsg) != len(want) {
				t.Errorf("stopped sweep logged %q, want %q at INFO and no WARN", got, want)
			}
			if got, _ := rec.AttrValue(reclaimedMsg, "count"); got != tc.count {
				t.Errorf("stopped sweep removed count = %q, want %q", got, tc.count)
			}
		})
	}
}

// reclaimSpecs is one database on the server whose folder the reclaim tests
// plant temps in, dbhost_5432.
var reclaimSpecs = []spec.DBSpec{{Host: "dbhost", Port: 5432, DBName: "myapp", User: "u"}}

// A temp in a folder of DUMP_DIR that is no configured server's is another
// program's, so the sweep leaves it alone.
func TestReclaimOrphansLeavesOtherFolders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	other := filepath.Join(dir, "other-app")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(other, filesafe.TempName())
	writeFile(t, temp)

	ReclaimOrphans(t.Context(), dir, reclaimSpecs, slog.New(slog.DiscardHandler))

	if _, err := os.Stat(temp); err != nil {
		t.Errorf("another folder's temp was reclaimed: %v", err)
	}
}

// The sweep runs in the DUMP_DIR folder the cycle holds open: once that folder
// is moved away and another put at its path, the held one is swept and the
// new one is left alone.
func TestReclaimOrphansSweepsTheHeldFolder(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dir := filepath.Join(base, "dumps")
	for _, d := range []string{dir, filepath.Join(dir, "dbhost_5432")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	held := filepath.Join(dir, "dbhost_5432", filesafe.TempName())
	writeFile(t, held)
	root := testRoot(t, dir)
	moved := filepath.Join(base, "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dbhost_5432"), 0o700); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(dir, "dbhost_5432", filesafe.TempName())
	writeFile(t, planted)

	reclaimOrphans(t.Context(), root, reclaimSpecs, slog.New(slog.DiscardHandler))

	if _, err := os.Stat(filepath.Join(moved, "dbhost_5432", filepath.Base(held))); !os.IsNotExist(err) {
		t.Errorf("the held folder's temp: stat err = %v, want it reclaimed", err)
	}
	if _, err := os.Stat(planted); err != nil {
		t.Errorf("the folder now at the path lost its temp: %v", err)
	}
}

// Crash-orphaned filesafe temps are reclaimed from the per-server
// subdirectories where the app stages dump temps; committed dumps are left
// alone.
func TestReclaimOrphansReapsServerSubdirs(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "dbhost_5432")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	subTemp := filepath.Join(sub, ".atomicfile-456.tmp")
	keepDump := filepath.Join(sub, "myapp.dump")
	writeFile(t, subTemp)
	writeFile(t, keepDump)

	ReclaimOrphans(t.Context(), dir, reclaimSpecs, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := os.Stat(subTemp); !os.IsNotExist(err) {
		t.Errorf("%s still exists; want it reclaimed", subTemp)
	}
	if _, err := os.Stat(keepDump); err != nil {
		t.Errorf("committed dump %s was touched by reclaim: %v", keepDump, err)
	}
}

// The DUMP_DIR root is scanned too: obs.Preflight's writability probe lands
// there as an atomicfile-shaped temp, and a directory that accepts a write but
// denies the unlink leaks one that only this sweep can reclaim. Only
// filesafe's exact temp shape is eligible; an operator's own root files
// must survive.
func TestReclaimOrphansReapsRootProbeLeftovers(t *testing.T) {
	dir := t.TempDir()
	leakedProbe := filepath.Join(dir, filesafe.TempName())
	operatorFile := filepath.Join(dir, "README-restore-steps.txt")
	operatorLookalike := filepath.Join(dir, ".atomicfile-notes.tmp")
	writeFile(t, leakedProbe)
	writeFile(t, operatorFile)
	writeFile(t, operatorLookalike)

	ReclaimOrphans(t.Context(), dir, reclaimSpecs, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := os.Stat(leakedProbe); !os.IsNotExist(err) {
		t.Errorf("leaked preflight probe %s still exists; want it reclaimed", leakedProbe)
	}
	if _, err := os.Stat(operatorFile); err != nil {
		t.Errorf("operator's own root file %s was reclaimed: %v", operatorFile, err)
	}
	if _, err := os.Stat(operatorLookalike); err != nil {
		t.Errorf("prefix-alike root file %s was reclaimed: %v", operatorLookalike, err)
	}
}

// A file that only resembles a temp (non-digit middle) and a directory named
// like one are never reclaimed: only filesafe's exact
// ".atomicfile-<digits>.tmp" shape for regular files is eligible.
func TestReclaimOrphansLeavesNonTemps(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "dbhost_5432")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	notTemp := filepath.Join(sub, ".atomicfile-notes.tmp")
	writeFile(t, notTemp)
	tempDir := filepath.Join(sub, ".atomicfile-789.tmp")
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	ReclaimOrphans(t.Context(), dir, reclaimSpecs, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := os.Stat(notTemp); err != nil {
		t.Errorf("non-temp %s was reclaimed: %v", notTemp, err)
	}
	if _, err := os.Stat(tempDir); err != nil {
		t.Errorf("directory %s was reclaimed: %v", tempDir, err)
	}
}

// A missing DUMP_DIR is tolerated: the scan is best-effort and must not panic
// or create anything.
func TestReclaimOrphansMissingDirIsNoop(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does-not-exist")
	ReclaimOrphans(t.Context(), dir, reclaimSpecs, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("reclaim created the missing dir %s", dir)
	}
}

// The reclaim count reaches the caller's own supplied logger, not a process
// default: it is the operator's only record that orphans were accumulating.
func TestReclaimOrphansReportsTheReclaimToTheSuppliedLogger(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sub := filepath.Join(dir, "dbhost_5432")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(sub, ".atomicfile-456.tmp"))

	logger, rec := capture.New()
	ReclaimOrphans(t.Context(), dir, reclaimSpecs, logger)

	got, ok := rec.AttrValue(reclaimedMsg, "count")
	if !ok {
		t.Fatalf("ReclaimOrphans(dir with 1 orphan) logged %v, want a %q line on the supplied logger",
			rec.Messages(), reclaimedMsg)
	}
	if got != "1" {
		t.Errorf("ReclaimOrphans(dir with 1 orphan) logged count = %q, want %q", got, "1")
	}
}

// A sweep with nothing to reclaim stays silent, or every clean run would
// report a problem it does not have.
func TestReclaimOrphansCleanSweepIsSilent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sub := filepath.Join(dir, "dbhost_5432")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(sub, "app.dump"))

	logger, rec := capture.New()
	ReclaimOrphans(t.Context(), dir, reclaimSpecs, logger)

	if rec.Len() != 0 {
		t.Errorf("ReclaimOrphans(clean dir) logged %v, want no output", rec.Messages())
	}
}

// A readable directory records no cleanup failure; a sweep's per-folder
// warning is reserved for a folder it could not open or walk.
func TestSweepDirReadableDirReportsCleanCounts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".atomicfile-456.tmp"))

	var sw sweep
	sw.dir(t.Context(), testRoot(t, dir), "")

	if sw.removed != 1 || sw.unreclaimed != 0 || len(sw.failures) != 0 {
		t.Errorf("sweep of a readable dir with 1 orphan = (%d, %d, %v), want (1, 0, none)", sw.removed, sw.unreclaimed, sw.failures)
	}
}

// A temp the sweep sees and cannot unlink is reported, not silently dropped:
// obs.Preflight's ladder only probes the DUMP_DIR root, so a per-server
// subdirectory that refuses an unlink is outside its reach. A folder without
// write permission refuses the unlink while it still lists the temp; root
// bypasses that check, so the test skips for root.
func TestReclaimOrphansReportsUnreclaimableTemps(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses the directory permission this case needs")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "dbhost_5432")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	orphan := filepath.Join(sub, ".atomicfile-789.tmp")
	writeFile(t, orphan)
	// r-x: the entry is listable (a candidate) but the unlink is denied.
	if err := os.Chmod(sub, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })

	var sw sweep
	sw.dir(t.Context(), testRoot(t, dir), "dbhost_5432")
	removed, unreclaimed := sw.removed, sw.unreclaimed
	if removed != 0 {
		t.Errorf("removed = %d, want 0: the unlink is denied", removed)
	}
	if unreclaimed != 1 {
		t.Errorf("unreclaimed = %d, want 1: the orphan was seen and could not be unlinked", unreclaimed)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Errorf("orphan %s should still be there: %v", orphan, err)
	}
}

// The flat sweep can never report Unreadable: filesafe increments that
// counter only for a path below the swept directory, and every sweep here is
// one directory deep. The per-server loop visiting each subdirectory directly
// is what actually guards against an unreadable one going unnoticed.
func TestSweepDirUnreadableSubdirIsNotCounted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses the directory-mode restriction this case needs")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(locked, ".atomicfile-321.tmp"))
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	var sw sweep
	sw.dir(t.Context(), testRoot(t, dir), "")
	if sw.removed != 0 || sw.unreclaimed != 0 {
		t.Errorf("flat sweep = (%d, %d), want (0, 0): a subdirectory is out of a flat sweep's reach",
			sw.removed, sw.unreclaimed)
	}
}

// A sweep that cannot open a server folder names the setting, the folder and
// the failure's class, never DUMP_DIR's value or the error's path, and a
// folder name with a control character is logged without it.
func TestSweepDirNamesTheFolderNotThePath(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "dumps-canary")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"dbhost_5432": "dbhost_5432", "db\x1b[2Jhost": textsafe.SanitizeSingleLineBounded("db\x1b[2Jhost", maxFolderName)} {
		writeFile(t, filepath.Join(dir, name))
		logger, rec := capture.New()
		var sw sweep
		sw.dir(t.Context(), testRoot(t, dir), name)
		sw.report(t.Context(), logger)
		requireSweepFailure(t, rec, map[capture.AttrName]string{"setting": "DUMP_DIR", "server": want, "reason": "a part of the path is not a folder"})
		if strings.ContainsRune(want, 0x1b) {
			t.Errorf("logged folder %q keeps the control character", want)
		}
	}
}

// A dump folder that is not a folder fails the sweep with the same line, where
// only a missing one sweeps nothing in silence.
func TestReclaimOrphansReportsAnUnreadableDumpFolder(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "dumps-canary")
	writeFile(t, dir)

	logger, rec := capture.New()
	ReclaimOrphans(t.Context(), dir, reclaimSpecs, logger)

	requireSweepFailure(t, rec, map[capture.AttrName]string{"setting": "DUMP_DIR", "reason": "a part of the path is not a folder"})
}

// requireSweepFailure requires one record, the WARN "stale temp cleanup
// failed" with exactly want's attributes, and nothing that names the
// dumps-canary folder.
func requireSweepFailure(t *testing.T, rec *capture.Recorder, want map[capture.AttrName]string) {
	t.Helper()
	const msg = "stale temp cleanup failed"
	if rec.Len() != 1 || rec.CountLevel(slog.LevelWarn, msg) != 1 {
		t.Fatalf("log = %q, want one WARN %q", rec.Messages(), msg)
	}
	r := rec.Records()[0]
	if r.NumAttrs() != len(want) {
		t.Errorf("attributes = %d, want %d", r.NumAttrs(), len(want))
	}
	for key, value := range want {
		if got, ok := rec.AttrValueExact(msg, key); !ok || got != value {
			t.Errorf("%s = %q (logged %t), want %q", key, got, ok, value)
		}
	}
	if strings.Contains(r.Message, "dumps-canary") || rec.AttrContains("", "", "dumps-canary") {
		t.Errorf("record %q carries the dump folder's path", r.Message)
	}
}

// A DUMP_DIR moved away between openDumpDir's check and its open is a race,
// not an absence: the start-up sweep reports it and sweeps nothing.
func TestReclaimOrphansReportsADumpDirMovedDuringTheOpen(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dumps")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	temp := filesafe.TempName()
	writeFile(t, filepath.Join(dir, temp))
	defer func(orig func(string) (*os.Root, error)) { openRoot = orig }(openRoot)
	openRoot = func(name string) (*os.Root, error) {
		if err := os.Rename(dir, filepath.Join(base, "moved")); err != nil {
			t.Fatal(err)
		}
		return os.OpenRoot(name)
	}

	logger, rec := capture.New()
	ReclaimOrphans(t.Context(), dir, reclaimSpecs, logger)

	requireSweepFailure(t, rec, map[capture.AttrName]string{"setting": "DUMP_DIR", "reason": "it changed while it was opened"})
	if _, err := os.Stat(filepath.Join(base, "moved", temp)); err != nil {
		t.Errorf("the moved folder's temp: %v, want it left alone", err)
	}
}

// Run sweeps the DUMP_DIR folder its cycle holds: when that folder is moved
// away and another put at its path right after the cycle opens it, the held
// folder's temp is reclaimed and the new folder's is left alone.
func TestRunSweepsTheDumpDirItHolds(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dumps")
	if err := os.MkdirAll(filepath.Join(dir, "h_5432"), 0o700); err != nil {
		t.Fatal(err)
	}
	held := filesafe.TempName()
	writeFile(t, filepath.Join(dir, "h_5432", held))
	moved := filepath.Join(base, "moved")
	planted := filepath.Join(dir, "h_5432", filesafe.TempName())
	swapped := false
	defer func(orig func(string) (*os.Root, error)) { openRoot = orig }(openRoot)
	openRoot = func(name string) (*os.Root, error) {
		root, err := os.OpenRoot(name)
		if err != nil || swapped {
			return root, err
		}
		swapped = true
		if err := os.Rename(dir, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(planted), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, planted)
		return root, nil
	}

	var buf bytes.Buffer
	captureOrchestrator(t, dir, 1, &buf).Run(deadlineCtx(t))

	if !swapped {
		t.Fatal("setup: Run never opened DUMP_DIR through openRoot")
	}
	if _, err := os.Stat(filepath.Join(moved, "h_5432", held)); !os.IsNotExist(err) {
		t.Errorf("the held folder's temp: stat err = %v, want it reclaimed", err)
	}
	if _, err := os.Stat(planted); err != nil {
		t.Errorf("the folder now at the path lost its temp: %v", err)
	}
}

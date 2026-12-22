package dump

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// dirCanary is part of a DUMP_DIR that passes the ".." check but cannot hold
// dumps; it stands for a credential an operator pasted into the setting.
const dirCanary = "pgad-dir-canary"

// A DUMP_DIR that cannot hold dumps (here a regular file) is named by its
// setting in the result's detail and every log line of the cycle, never by
// its path or an os error that quotes it.
func TestRunNeverNamesAnUnusableDumpDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), dirCanary)
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	o := New(&Params{
		PG:          &fakePG{},
		Logger:      slog.New(slog.NewTextHandler(&logs, nil)),
		Now:         fixedNow(),
		DumpDir:     dir,
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
		FreeKBWarn:  1,
	})
	o.freeSpace = func(d string) (int64, error) { return 0, &os.PathError{Op: "statfs", Path: d, Err: errors.New("boom")} }

	res := o.Run(deadlineCtx(t))

	if len(res) != 1 || res[0].Reason != reasonMkdirFailed {
		t.Fatalf("results = %+v, want one mkdir_failed", res)
	}
	detail := res[0].Detail
	if !strings.Contains(detail, "DUMP_DIR") {
		t.Errorf("detail = %q, want it to name DUMP_DIR", detail)
	}
	if strings.Contains(detail, dirCanary) {
		t.Errorf("detail = %q carries the DUMP_DIR path", detail)
	}
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, dirCanary) {
			t.Errorf("log line carries the DUMP_DIR path: %s", line)
		}
	}
	if !strings.Contains(logs.String(), "cannot check free disk space") {
		t.Errorf("no free-space line, so this test checks nothing; log:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "cannot record the cycle outcome") {
		t.Errorf("a cycle that could not open DUMP_DIR tried to write its record there; log:\n%s", logs.String())
	}
}

// A last-run record the cycle cannot write (a folder holds its name) is
// reported by DUMP_DIR and the record's name, never by the folder's path.
func TestRunNeverNamesTheDumpDirOfAnUnwritableRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), dirCanary)
	if err := os.MkdirAll(filepath.Join(dir, stampName), 0o700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	o := New(&Params{
		PG: &fakePG{}, Logger: slog.New(slog.NewTextHandler(&logs, nil)), Now: fixedNow(), DumpDir: dir,
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second, Concurrency: 1,
	})

	if res := o.Run(deadlineCtx(t)); len(res) != 1 || res[0].Reason != ReasonOK {
		t.Fatalf("results = %+v, want one ok", res)
	}
	if !strings.Contains(logs.String(), "cannot record the cycle outcome") {
		t.Fatalf("no record failure line, so this test checks nothing; log:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), dirCanary) {
		t.Errorf("a log line carries the DUMP_DIR path; log:\n%s", logs.String())
	}
}

// A dump target the final replace cannot take is reported by DUMP_DIR and
// the stage, never by the target path.
func TestStageAndReplaceRenameFailedNeverNamesThePath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), dirCanary)
	if err := os.MkdirAll(filepath.Join(dir, "app.dump"), 0o700); err != nil {
		t.Fatal(err)
	}
	pg := &fakePG{dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
		_, _ = io.WriteString(w, "complete-archive")
		return 0, "", nil
	}}

	res := stageAndReplace(deadlineCtx(t), pg, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})

	if res.Reason != reasonRenameFailed {
		t.Fatalf("reason = %q, want rename_failed", res.Reason)
	}
	if !strings.Contains(res.Detail, "DUMP_DIR") || strings.Contains(res.Detail, dirCanary) {
		t.Errorf("detail = %q, want it to name DUMP_DIR and not its path", res.Detail)
	}
}

// A commit failure is classified by the phase that failed.
func TestStageAndReplaceClassifiesACommitFailureByPhase(t *testing.T) {
	conn := Conn{Host: "h", Port: 5432, DBName: "app", User: "u"}

	t.Run("a folder created at an absent name fails the rename", func(t *testing.T) {
		dir := t.TempDir()
		pg := &fakePG{verify: func(context.Context, *os.File) error {
			return os.MkdirAll(filepath.Join(dir, "app.dump", "x"), 0o700)
		}}
		res := stageAndReplace(deadlineCtx(t), pg, testRoot(t, dir), "app.dump", conn)
		var errno syscall.Errno
		if we, ok := errors.AsType[*filesafe.WriteError](res.cause); !ok || we.Phase != filesafe.PhaseRename || !errors.As(res.cause, &errno) {
			t.Fatalf("cause = %v, want a PhaseRename write error with an errno, so this case checks nothing", res.cause)
		}
		// Linux answers EEXIST for a non-empty folder; other filesystems say
		// EISDIR or ENOTEMPTY.
		phrase, ok := map[syscall.Errno]string{
			syscall.EEXIST:    "something already holds the name",
			syscall.EISDIR:    "a folder or special file is in the way",
			syscall.ENOTEMPTY: "a folder or special file is in the way",
		}[errno]
		if !ok {
			t.Fatalf("rename onto a folder = %v, want EEXIST, EISDIR or ENOTEMPTY", errno)
		}
		want := "DUMP_DIR: the dump file's rename failed (" + phrase + "); the previous dump is kept unless the rename took effect"
		if res.Reason != "rename_failed" || res.Detail != want {
			t.Errorf("result = (%q, %q), want (rename_failed, %q)", res.Reason, res.Detail, want)
		}
	})

	t.Run("a staging failure is other and keeps the previous dump", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "app.dump")
		if err := os.WriteFile(target, []byte("KNOWN-GOOD"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Closing the staged descriptor makes Commit fail when it sets the mode.
		pg := &fakePG{verify: func(_ context.Context, f *os.File) error { return f.Close() }}
		res := stageAndReplace(deadlineCtx(t), pg, testRoot(t, dir), "app.dump", conn)
		if we, ok := errors.AsType[*filesafe.WriteError](res.cause); !ok || we.Phase != filesafe.PhaseTempChmod {
			t.Fatalf("cause = %v, want a PhaseTempChmod write error, so this case checks nothing", res.cause)
		}
		want := "DUMP_DIR: cannot finish the dump file (a filesystem error); the previous dump is kept"
		if res.Reason != "other" || res.Detail != want {
			t.Errorf("result = (%q, %q), want (other, %q)", res.Reason, res.Detail, want)
		}
		if b, err := os.ReadFile(target); err != nil || string(b) != "KNOWN-GOOD" {
			t.Errorf("previous dump = %q, %v; want it kept", b, err)
		}
	})

	t.Run("a full filesystem at the sync is other and names the cause", func(t *testing.T) {
		res := commitFailed(t.Context(), fmt.Errorf("%w: %w", &filesafe.WriteError{Phase: filesafe.PhaseTempSync}, syscall.ENOSPC))
		want := "DUMP_DIR: cannot finish the dump file (the filesystem is full); the previous dump is kept"
		if res.Reason != "other" || res.Detail != want {
			t.Errorf("result = (%q, %q), want (other, %q)", res.Reason, res.Detail, want)
		}
		requireCause(t, res, filesafe.PhaseTempSync, syscall.ENOSPC)
	})

	t.Run("a full filesystem at the rename names the cause", func(t *testing.T) {
		cause := fmt.Errorf("%w: %w", &filesafe.WriteError{Phase: filesafe.PhaseRename}, syscall.ENOSPC)
		res := commitFailed(t.Context(), cause)
		want := "DUMP_DIR: the dump file's rename failed (the filesystem is full); the previous dump is kept unless the rename took effect"
		if res.Reason != "rename_failed" || res.Detail != want {
			t.Errorf("result = (%q, %q), want (rename_failed, %q)", res.Reason, res.Detail, want)
		}
		requireCause(t, res, filesafe.PhaseRename, syscall.ENOSPC)
	})

	t.Run("a failed rename wins over an ended context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if res := commitFailed(ctx, fmt.Errorf("commit: %w", &filesafe.WriteError{Phase: filesafe.PhaseRename})); res.Reason != "rename_failed" {
			t.Errorf("rename failure after a stop = %q, want rename_failed", res.Reason)
		}
		if res := commitFailed(ctx, &filesafe.WriteError{Phase: filesafe.PhaseTempSync}); res.Reason != "killed" {
			t.Errorf("sync failure after a stop = %q, want killed", res.Reason)
		}
	})
}

// A refusal at the dump's name before staging is rename_failed under a live
// context; a stop wins over it, as over any failure before the rename.
func TestCreateFailedLetsAStopWin(t *testing.T) {
	refused := fmt.Errorf("filesafe: %w", filesafe.ErrNotRegular)
	if res := createFailed(t.Context(), refused); res.Reason != "rename_failed" {
		t.Errorf("refusal under a live context = %q, want rename_failed", res.Reason)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if res := createFailed(ctx, refused); res.Reason != "killed" {
		t.Errorf("refusal after a stop = %q, want killed", res.Reason)
	}
}

// A temp name another file took is filesafe's own collision, never a refusal
// at the dump's name: other, with the previous dump kept.
func TestCreateFailedTempNameCollisionIsOther(t *testing.T) {
	res := createFailed(t.Context(), fmt.Errorf("%w: %w", &filesafe.WriteError{Phase: filesafe.PhaseTempCreate}, syscall.EEXIST))
	if want := "cannot create temp file: something already holds the name"; res.Reason != "other" || res.Detail != want {
		t.Errorf("result = (%q, %q), want (other, %q)", res.Reason, res.Detail, want)
	}
	requireCause(t, res, filesafe.PhaseTempCreate, syscall.EEXIST)
}

// requireCause fails unless res keeps the failure's own error: a write error
// at phase whose errno is errno.
func requireCause(t *testing.T, res Result, phase filesafe.WritePhase, errno syscall.Errno) {
	t.Helper()
	if we, ok := errors.AsType[*filesafe.WriteError](res.cause); !ok || we.Phase != phase || !errors.Is(res.cause, errno) {
		t.Errorf("cause = %v, want a %v write error matching %v", res.cause, phase, errno)
	}
}

// A plain error from a tool, such as the stop's kill reaching it as a signal,
// is killed once the stop has ended the context and other while it is live;
// the tool's own exit and the archive's refusal stand either way.
func TestAStopWinsOverAnUnclassifiedToolFailure(t *testing.T) {
	conn := Conn{Host: "h", Port: 5432, DBName: "app", User: "u"}
	signalled := errors.New("ended by a signal (signal: killed)")
	for _, tc := range []struct {
		name    string
		pg      func(stop func()) *fakePG
		stopped Reason
		live    Reason
	}{
		{"a plain pg_dump error", func(stop func()) *fakePG {
			return &fakePG{dump: func(context.Context, Conn, io.Writer) (int, string, error) {
				stop()
				return 0, "", signalled
			}}
		}, "killed", "other"},
		{"a plain check error", func(stop func()) *fakePG {
			return &fakePG{verify: func(context.Context, *os.File) error {
				stop()
				return signalled
			}}
		}, "killed", "other"},
		{"pg_dump's own exit", func(stop func()) *fakePG {
			return &fakePG{dump: func(context.Context, Conn, io.Writer) (int, string, error) {
				stop()
				return 1, "pg_dump exited 1", nil
			}}
		}, "pg_error", "pg_error"},
		{"a failed stat of the staged file", func(stop func()) *fakePG {
			return &fakePG{dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
				_ = w.(*os.File).Close()
				stop()
				return 0, "", nil
			}}
		}, "killed", "other"},
		{"the archive's refusal", func(stop func()) *fakePG {
			return &fakePG{verify: func(context.Context, *os.File) error {
				stop()
				return ErrUnreadableArchive
			}}
		}, "truncated", "truncated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(deadlineCtx(t))
			defer cancel()
			if res := stageAndReplace(ctx, tc.pg(cancel), testRoot(t, t.TempDir()), "app.dump", conn); res.Reason != tc.stopped {
				t.Errorf("after a stop: reason = %q (%q), want %q", res.Reason, res.Detail, tc.stopped)
			}
			if res := stageAndReplace(deadlineCtx(t), tc.pg(func() {}), testRoot(t, t.TempDir()), "app.dump", conn); res.Reason != tc.live {
				t.Errorf("live: reason = %q (%q), want %q", res.Reason, res.Detail, tc.live)
			}
		})
	}

	t.Run("a plain probe error", func(t *testing.T) {
		probe := func(stop func()) *fakePG {
			return &fakePG{probe: func(context.Context, Conn) (int, FailKind, error) {
				stop()
				return 0, FailNone, signalled
			}}
		}
		ctx, cancel := context.WithCancel(deadlineCtx(t))
		defer cancel()
		if res := dumpOrchestratorWith(t, probe(cancel)).Run(ctx); res[0].Reason != "killed" {
			t.Errorf("after a stop: reason = %q (%q), want killed", res[0].Reason, res[0].Detail)
		}
		if res := dumpOrchestratorWith(t, probe(func() {})).Run(deadlineCtx(t)); res[0].Reason != "other" || res[0].Detail != signalled.Error() {
			t.Errorf("live: result = (%q, %q), want (other, %q)", res[0].Reason, res[0].Detail, signalled)
		}
	})

	t.Run("a probe its own deadline ended", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for kind, want := range map[FailKind]Reason{FailNone: "timeout", FailAuth: "auth_error"} {
				pg := &fakePG{probe: func(ctx context.Context, _ Conn) (int, FailKind, error) {
					<-ctx.Done()
					return 0, kind, signalled
				}}
				if res := dumpOrchestratorWith(t, pg).Run(t.Context()); res[0].Reason != want {
					t.Errorf("kind %v at the probe deadline: reason = %q (%q), want %q", kind, res[0].Reason, res[0].Detail, want)
				}
			}
		})
	})

	t.Run("a dump its own deadline ended", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pg := &fakePG{dump: func(ctx context.Context, _ Conn, _ io.Writer) (int, string, error) {
				if _, ok := ctx.Deadline(); !ok {
					return 0, "", errors.New("the dump ran without DUMP_TIMEOUT")
				}
				<-ctx.Done()
				return 0, "", signalled
			}}
			if res := dumpOrchestratorWith(t, pg).Run(t.Context()); res[0].Reason != "timeout" {
				t.Errorf("at the dump deadline: reason = %q (%q), want timeout", res[0].Reason, res[0].Detail)
			}
		})
	})
}

// A folder or name failure after the probe is the stop's once the stop has
// ended the context, and its own result while the context is live.
func TestAStopWinsOverADumpFolderFailure(t *testing.T) {
	stopAtProbe := func(stop func()) *fakePG {
		return &fakePG{probe: func(context.Context, Conn) (int, FailKind, error) {
			stop()
			return 18, FailNone, nil
		}}
	}
	for _, tc := range []struct {
		name   string
		set    func(t *testing.T) (dumpDir string, keep int, now time.Time)
		live   Reason
		detail string
	}{
		{"a refused DUMP_DIR", func(t *testing.T) (string, int, time.Time) {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(t.TempDir(), link); err != nil {
				t.Fatal(err)
			}
			return link, 1, time.Now()
		}, "mkdir_failed", "DUMP_DIR: cannot set up the dump folder (it is a symbolic link); this database was not dumped"},
		{"a refused server folder", func(t *testing.T) (string, int, time.Time) {
			dir := t.TempDir()
			if err := os.Symlink(t.TempDir(), filepath.Join(dir, "h_5432")); err != nil {
				t.Fatal(err)
			}
			return dir, 1, time.Now()
		}, "mkdir_failed", "DUMP_DIR: cannot set up the server folder h_5432 (it is a symbolic link); this database was not dumped"},
		{"no dump name left", func(t *testing.T) (string, int, time.Time) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "h_5432"), 0o700); err != nil {
				t.Fatal(err)
			}
			last := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
			writeFile(t, filepath.Join(dir, "h_5432", dumpNameAt("app", last)))
			return dir, 2, last
		}, "other", errNoDumpName.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stopped := range []bool{true, false} {
				dumpDir, keep, now := tc.set(t)
				ctx, cancel := context.WithCancel(deadlineCtx(t))
				stop := func() {}
				if stopped {
					stop = cancel
				}
				res := New(&Params{
					PG: stopAtProbe(stop), Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return now },
					DumpDir: dumpDir, Specs: []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
					DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: keep,
				}).Run(ctx)
				cancel()
				switch {
				case stopped && res[0].Reason != "killed":
					t.Errorf("after a stop: result = (%q, %q), want killed", res[0].Reason, res[0].Detail)
				case !stopped && (res[0].Reason != tc.live || res[0].Detail != tc.detail):
					t.Errorf("live: result = (%q, %q), want (%q, %q)", res[0].Reason, res[0].Detail, tc.live, tc.detail)
				}
				if res[0].Host != "h" || res[0].Port != 5432 || res[0].DBName != "app" || res[0].ServerVersion != 18 {
					t.Errorf("result identity = (%q, %d, %q, %d), want (h, 5432, app, 18)", res[0].Host, res[0].Port, res[0].DBName, res[0].ServerVersion)
				}
			}
		})
	}
}

// dumpOrchestratorWith is an orchestrator over one database on pg.
func dumpOrchestratorWith(t *testing.T, pg PGTool) *Orchestrator {
	t.Helper()
	return New(&Params{
		PG:          pg,
		Logger:      slog.New(slog.DiscardHandler),
		DumpDir:     t.TempDir(),
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})
}

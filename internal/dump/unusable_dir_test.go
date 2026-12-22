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
		want := "DUMP_DIR: the dump file's rename failed (something already holds the name); " +
			"the previous dump is kept unless the rename took effect"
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
	})

	t.Run("a full filesystem at the rename names the cause", func(t *testing.T) {
		cause := fmt.Errorf("%w: %w", &filesafe.WriteError{Phase: filesafe.PhaseRename}, syscall.ENOSPC)
		res := commitFailed(t.Context(), cause)
		want := "DUMP_DIR: the dump file's rename failed (the filesystem is full); the previous dump is kept unless the rename took effect"
		if res.Reason != "rename_failed" || res.Detail != want || !errors.Is(res.cause, syscall.ENOSPC) {
			t.Errorf("result = (%q, %q, cause %v), want (rename_failed, %q, the ENOSPC cause)", res.Reason, res.Detail, res.cause, want)
		}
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

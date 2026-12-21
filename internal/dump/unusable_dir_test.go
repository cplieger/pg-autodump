package dump

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// A rename that fails after staging may still have taken effect, so its
// detail promises neither outcome; a refusal at the name before staging keeps
// the previous dump. A folder swapped in at the name while the dump is
// verified makes the rename itself fail.
func TestStageAndReplaceDetailFollowsTheFailedPhase(t *testing.T) {
	dir := t.TempDir()
	pg := &fakePG{verify: func(context.Context, *os.File) error {
		return os.MkdirAll(filepath.Join(dir, "app.dump", "x"), 0o700)
	}}

	res := stageAndReplace(deadlineCtx(t), pg, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})

	if res.Reason != reasonRenameFailed || res.Detail != commitFailedDetail {
		t.Errorf("rename over a folder swapped in: (%q, %q), want rename_failed with commitFailedDetail", res.Reason, res.Detail)
	}
	if got := commitDetail(errors.New("before the rename")); got != replaceFailedDetail {
		t.Errorf("commitDetail(an error of no write phase) = %q, want replaceFailedDetail", got)
	}
}

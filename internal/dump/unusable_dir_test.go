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
// setting in the POST /api/dumps/run result and every log line of the cycle,
// never by its path or an os error that quotes it.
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
	body := res[0].BodyDetail()
	if !strings.Contains(body, "DUMP_DIR") {
		t.Errorf("POST /api/dumps/run detail = %q, want it to name DUMP_DIR", body)
	}
	if strings.Contains(body, dirCanary) {
		t.Errorf("POST /api/dumps/run detail = %q carries the DUMP_DIR path", body)
	}
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, dirCanary) {
			t.Errorf("log line carries the DUMP_DIR path: %s", line)
		}
	}
	for _, msg := range []string{"cannot check free disk space", "cannot record the cycle outcome"} {
		if !strings.Contains(logs.String(), msg) {
			t.Errorf("no %q line, so this test checks nothing; log:\n%s", msg, logs.String())
		}
	}
}

// A dump target the final replace cannot take is reported to
// POST /api/dumps/run by DUMP_DIR and the stage, never by the target path.
func TestStageAndReplaceRenameFailedNeverNamesThePath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), dirCanary)
	if err := os.MkdirAll(filepath.Join(dir, "app.dump"), 0o700); err != nil {
		t.Fatal(err)
	}
	pg := &fakePG{dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
		_, _ = io.WriteString(w, "complete-archive")
		return 0, "", nil
	}}

	res := stageAndReplace(deadlineCtx(t), pg, dir, "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})

	if res.Reason != reasonRenameFailed {
		t.Fatalf("reason = %q, want rename_failed", res.Reason)
	}
	body := res.BodyDetail()
	if !strings.Contains(body, "DUMP_DIR") || strings.Contains(body, dirCanary) {
		t.Errorf("POST /api/dumps/run detail = %q, want it to name DUMP_DIR and not its path", body)
	}
}

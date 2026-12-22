package dump

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// A dump replaces the previous one only once it is verified: every failure
// before the rename keeps the previous dump.
func TestDumpToReplacesOnlyAVerifiedDump(t *testing.T) {
	const dbname = "app"
	tests := []struct {
		name       string
		pg         *fakePG
		wantReason Reason
		wantDetail string // checked when set
		wantFile   bool   // should <dbname>.dump exist with new content afterward
	}{
		{
			name: "ok writes and replaces",
			pg: &fakePG{dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
				_, _ = io.WriteString(w, "newdump")
				return 0, "", nil
			}},
			wantReason: ReasonOK,
			wantFile:   true,
		},
		{
			name:       "empty dump is rejected",
			pg:         &fakePG{dump: func(_ context.Context, _ Conn, _ io.Writer) (int, string, error) { return 0, "", nil }},
			wantReason: reasonEmpty,
		},
		{
			name: "truncated dump is rejected",
			pg: &fakePG{
				dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
					_, _ = io.WriteString(w, "partial")
					return 0, "", nil
				},
				verify: func(_ context.Context, _ *os.File) error {
					return fmt.Errorf("%w: pg_restore --list exited 1", ErrUnreadableArchive)
				},
			},
			wantReason: reasonTruncated,
			wantDetail: "pg_restore --list failed (TOC unreadable): pg_restore --list exited 1",
		},
		{
			name: "a check that cannot run is other, not truncated",
			pg: &fakePG{verify: func(context.Context, *os.File) error {
				return errors.New("pg_restore --list: a client library failed to load")
			}},
			wantReason: reasonOther,
			wantDetail: "archive check failed: pg_restore --list: a client library failed to load",
		},
		{
			name: "non-zero exit is pg_error",
			pg: &fakePG{dump: func(_ context.Context, _ Conn, _ io.Writer) (int, string, error) {
				return 1, "pg_dump: the database does not exist", nil
			}},
			wantReason: ReasonPGError,
			wantDetail: "dump failed: pg_dump: the database does not exist",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dumpDir, server := serverFolder(t)
			target := filepath.Join(server, dbname+".dump")
			const known = "KNOWN-GOOD"
			if err := os.WriteFile(target, []byte(known), 0o600); err != nil {
				t.Fatal(err)
			}

			res := attempt(deadlineCtx(t), t, tt.pg, dumpDir)
			if res.Reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q (detail %q)", res.Reason, tt.wantReason, res.Detail)
			}
			if tt.wantDetail != "" && res.Detail != tt.wantDetail {
				t.Fatalf("detail = %q, want %q", res.Detail, tt.wantDetail)
			}

			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatalf("target missing: %v", err)
			}
			if tt.wantFile {
				if string(got) == known {
					t.Fatal("target was not replaced on success")
				}
			} else if string(got) != known {
				t.Fatalf("known-good backup was clobbered on failure: got %q", got)
			}
		})
	}
}

// The check reads the very file the dump was written to, never a reopen.
func TestDumpToVerifiesTheStagedHandle(t *testing.T) {
	var staged, verified *os.File
	pg := &fakePG{
		dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
			staged, _ = w.(*os.File)
			_, _ = io.WriteString(w, "complete-archive")
			return 0, "", nil
		},
		verify: func(_ context.Context, f *os.File) error { verified = f; return nil },
	}
	dumpDir, _ := serverFolder(t)
	res := attempt(deadlineCtx(t), t, pg, dumpDir)
	if res.Reason != ReasonOK || staged == nil || verified != staged {
		t.Errorf("reason %q, staged %p, verified %p; want ok and the staged handle verified", res.Reason, staged, verified)
	}
}

// A symbolic link at the dump's name is a destination refusal, rename_failed,
// and the link and its target stay as they were.
func TestDumpToRefusesALinkAtTheDumpName(t *testing.T) {
	dumpDir, dir := serverFolder(t)
	target := filepath.Join(t.TempDir(), "elsewhere")
	writeFile(t, target)
	if err := os.Symlink(target, filepath.Join(dir, "app.dump")); err != nil {
		t.Fatal(err)
	}
	res := attempt(deadlineCtx(t), t, &fakePG{}, dumpDir)
	if res.Reason != reasonRenameFailed {
		t.Errorf("reason = %q (detail %q), want rename_failed", res.Reason, res.Detail)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "x" {
		t.Errorf("the link's target = %q, %v; want it untouched", b, err)
	}
}

// A plain dump error under a live context is other, carrying the error's
// text.
func TestDumpToDumpErrorExitZero(t *testing.T) {
	t.Parallel()
	dumpDir, _ := serverFolder(t)
	pg := &fakePG{dump: func(_ context.Context, _ Conn, _ io.Writer) (int, string, error) {
		return 0, "", errors.New("pipe error")
	}}

	res := attempt(deadlineCtx(t), t, pg, dumpDir)

	if res.Reason != reasonOther {
		t.Fatalf("reason = %q, want other (dump error with exit 0)", res.Reason)
	}
	if res.Detail != "pipe error" {
		t.Fatalf("detail = %q, want %q (the dump error text)", res.Detail, "pipe error")
	}
}

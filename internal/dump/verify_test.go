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

func TestStageAndReplace(t *testing.T) {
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
				verify: func(_ context.Context, _ *os.File) error { return errors.New("TOC unreadable") },
			},
			wantReason: reasonTruncated,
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
			dir := t.TempDir()
			target := filepath.Join(dir, dbname+".dump")
			const known = "KNOWN-GOOD"
			if err := os.WriteFile(target, []byte(known), 0o600); err != nil {
				t.Fatal(err)
			}

			res := stageAndReplace(deadlineCtx(t), tt.pg, testRoot(t, dir), dbname+".dump", Conn{Host: "h", Port: 5432, DBName: dbname, User: "u"})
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

func TestStageAndReplaceContextTimeout(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	pg := &fakePG{dump: func(ctx context.Context, _ Conn, w io.Writer) (int, string, error) {
		cancel() // simulate the run being cancelled mid-dump
		_, _ = io.WriteString(w, "partial")
		return 0, "", ctx.Err()
	}}
	res := stageAndReplace(ctx, pg, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})
	if res.Reason != reasonKilled {
		t.Fatalf("reason = %q, want killed", res.Reason)
	}
}

// A cancel landing on pending.Commit must classify as killed/timeout, not
// rename_failed: filesafe's Commit checks ctx.Err() at the top of its
// temp-side barrier and returns a context-wrapped error, which must not be
// mistaken for a filesystem rename fault.
func TestStageAndReplaceCommitContextCancel(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	pg := &fakePG{
		dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
			_, _ = io.WriteString(w, "complete-archive")
			return 0, "", nil
		},
		verify: func(_ context.Context, _ *os.File) error {
			cancel() // cancel after a clean verify so the cancel lands on Commit
			return nil
		},
	}

	res := stageAndReplace(ctx, pg, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})

	if res.Reason != reasonKilled {
		t.Fatalf("reason = %q, want killed (a cancel during Commit must not be reported as rename_failed)", res.Reason)
	}
}

// A cancel landing while VerifyTOC runs must classify as killed/timeout, not
// truncated: the run was aborted, the staged file is not proven corrupt.
func TestStageAndReplaceVerifyContextCancel(t *testing.T) {
	t.Run("cancel during verify is killed not truncated", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		pg := &fakePG{
			dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
				_, _ = io.WriteString(w, "complete-archive")
				return 0, "", nil
			},
			verify: func(ctx context.Context, _ *os.File) error {
				cancel()
				return fmt.Errorf("verify aborted: %w", ctx.Err())
			},
		}

		res := stageAndReplace(ctx, pg, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})

		if res.Reason != reasonKilled {
			t.Fatalf("reason = %q, want killed (a cancel during VerifyTOC must not be reported as truncated)", res.Reason)
		}
	})

	t.Run("verify error under a live context is still truncated", func(t *testing.T) {
		dir := t.TempDir()
		pg := &fakePG{
			dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
				_, _ = io.WriteString(w, "partial")
				return 0, "", nil
			},
			verify: func(_ context.Context, _ *os.File) error { return errors.New("TOC unreadable") },
		}

		res := stageAndReplace(deadlineCtx(t), pg, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})

		if res.Reason != reasonTruncated {
			t.Fatalf("reason = %q, want truncated (live ctx; only the cancel branch flips to killed)", res.Reason)
		}
	})
}

// A cancel landing before filesafe creates the temp file must classify as
// killed/timeout, not the generic reasonOther.
func TestStageAndReplaceNewPendingContextCancel(t *testing.T) {
	dir := t.TempDir()
	// Pre-cancelled: t.Context() would not be dead before stageAndReplace runs.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := stageAndReplace(ctx, &fakePG{}, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})
	if res.Reason != reasonKilled {
		t.Fatalf("reason = %q, want killed (a cancel at temp-create must not be reasonOther)", res.Reason)
	}
}

// The check reads the very file the dump was written to, never a reopen.
func TestStageAndReplaceVerifiesTheStagedHandle(t *testing.T) {
	var staged, verified *os.File
	pg := &fakePG{
		dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
			staged, _ = w.(*os.File)
			_, _ = io.WriteString(w, "complete-archive")
			return 0, "", nil
		},
		verify: func(_ context.Context, f *os.File) error { verified = f; return nil },
	}
	res := stageAndReplace(deadlineCtx(t), pg, testRoot(t, t.TempDir()), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})
	if res.Reason != ReasonOK || staged == nil || verified != staged {
		t.Errorf("reason %q, staged %p, verified %p; want ok and the staged handle verified", res.Reason, staged, verified)
	}
}

// A symbolic link at the dump's name is a destination refusal, rename_failed,
// and the link and its target stay as they were.
func TestStageAndReplaceRefusesALinkAtTheDumpName(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere")
	writeFile(t, target)
	if err := os.Symlink(target, filepath.Join(dir, "app.dump")); err != nil {
		t.Fatal(err)
	}
	res := stageAndReplace(deadlineCtx(t), &fakePG{}, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})
	if res.Reason != reasonRenameFailed {
		t.Errorf("reason = %q (detail %q), want rename_failed", res.Reason, res.Detail)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "x" {
		t.Errorf("the link's target = %q, %v; want it untouched", b, err)
	}
}

// A real filesystem failure under a live context must classify as
// rename_failed. A folder put at the target after staging, while the archive
// is verified, makes the commit's rename fail.
func TestStageAndReplaceCommitRenameFailedLiveCtx(t *testing.T) {
	dir := t.TempDir()
	pg := &fakePG{
		dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
			_, _ = io.WriteString(w, "complete-archive")
			return 0, "", nil
		},
		verify: func(context.Context, *os.File) error {
			return os.Mkdir(filepath.Join(dir, "app.dump"), 0o755)
		},
	}

	res := stageAndReplace(deadlineCtx(t), pg, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})

	if res.Reason != reasonRenameFailed {
		t.Fatalf("reason = %q, want rename_failed (a live-ctx Commit failure must classify as rename_failed, not killed)", res.Reason)
	}
}

// A non-context dump error with a zero exit code classifies as reasonOther
// carrying the dump error text.
func TestStageAndReplaceDumpErrorExitZero(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pg := &fakePG{dump: func(_ context.Context, _ Conn, _ io.Writer) (int, string, error) {
		return 0, "", errors.New("pipe error")
	}}

	res := stageAndReplace(deadlineCtx(t), pg, testRoot(t, dir), "app.dump", Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})

	if res.Reason != reasonOther {
		t.Fatalf("reason = %q, want other (dump error with exit 0)", res.Reason)
	}
	if res.Detail != "pipe error" {
		t.Fatalf("detail = %q, want %q (the dump error text)", res.Detail, "pipe error")
	}
}

func TestStageAndReplaceUnwritableDir(t *testing.T) {
	res := stageAndReplace(deadlineCtx(t), &fakePG{}, goneRoot(t), "app.dump",
		Conn{Host: "h", Port: 5432, DBName: "app", User: "u"})
	if res.Reason != reasonOther {
		t.Fatalf("reason = %q, want other (the temp file cannot be created in a removed folder)", res.Reason)
	}
	if res.Detail == "" {
		t.Fatal("detail is empty, want a 'cannot create temp file' message")
	}
}

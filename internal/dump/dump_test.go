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
	"testing"
	"time"

	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// fixedNow pins the clock to a 2026 instant so dump filenames produced
// during a run sort after any 2020-era fixtures a test pre-creates.
func fixedNow() func() time.Time {
	t := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	return func() time.Time { return t }
}

func dumpOrchestrator(t *testing.T, dir string, keep int) *Orchestrator {
	t.Helper()
	return New(&Params{
		PG:          &fakePG{},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:         fixedNow(),
		DumpDir:     dir,
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
		Keep:        keep,
	})
}

func captureOrchestrator(t *testing.T, dir string, keep int, buf *bytes.Buffer) *Orchestrator {
	t.Helper()
	return New(&Params{
		PG:          &fakePG{},
		Logger:      slog.New(slog.NewTextHandler(buf, nil)),
		Now:         fixedNow(),
		DumpDir:     dir,
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
		Keep:        keep,
	})
}

func TestOrchestratorRunReportsEverySpec(t *testing.T) {
	specs := []spec.DBSpec{
		{Host: "h", Port: 5432, DBName: "good", User: "u"},
		{Invalid: "invalid format"},
		{Host: "h", Port: 5432, DBName: "dupe", User: "u", Invalid: "duplicate host:port:dbname, so the first one is kept", Duplicate: true},
	}
	orch := New(&Params{
		PG:          &fakePG{},
		DumpDir:     t.TempDir(),
		Specs:       specs,
		DumpTimeout: 30 * time.Second,
		Concurrency: 2,
	})
	results := orch.Run(deadlineCtx(t))

	if len(results) != len(specs) {
		t.Fatalf("len(results) = %d, want %d", len(results), len(specs))
	}
	if results[0].Reason != ReasonOK {
		t.Fatalf("valid spec reason = %q, want ok", results[0].Reason)
	}
	if results[1].Reason != ReasonInvalid {
		t.Fatalf("invalid spec reason = %q, want invalid", results[1].Reason)
	}
	if results[2].Reason != ReasonDuplicate {
		t.Fatalf("duplicate spec reason = %q, want duplicate", results[2].Reason)
	}
}

func TestOrchestratorProbeFailureClassified(t *testing.T) {
	orch := New(&Params{
		PG: &fakePG{probe: func(_ context.Context, _ Conn) (int, FailKind, error) {
			return 0, FailConnect, errors.New("connection refused")
		}},
		DumpDir:     t.TempDir(),
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})
	results := orch.Run(deadlineCtx(t))
	if results[0].Reason != reasonConnectError {
		t.Fatalf("reason = %q, want connect_error", results[0].Reason)
	}
}

// A probe's context error classifies as timeout or killed, while a classified
// kind wins over a deadline its own error carries, such as a dial timeout.
func TestOrchestratorProbeContextErrorClassified(t *testing.T) {
	t.Parallel()
	dialTimeout := fmt.Errorf("dial tcp: %w", context.DeadlineExceeded)
	tests := []struct {
		kind FailKind
		err  error
		want Reason
	}{
		{kind: FailNone, err: fmt.Errorf("psql: %w", context.DeadlineExceeded), want: reasonTimeout},
		{kind: FailNone, err: context.Canceled, want: reasonKilled},
		{kind: FailConnect, err: dialTimeout, want: reasonConnectError},
	}
	for _, tt := range tests {
		t.Run(string(tt.want), func(t *testing.T) {
			t.Parallel()
			orch := New(&Params{
				PG: &fakePG{probe: func(context.Context, Conn) (int, FailKind, error) {
					return 0, tt.kind, tt.err
				}},
				Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
				DumpDir:     t.TempDir(),
				Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
				DumpTimeout: 30 * time.Second,
				Concurrency: 1,
			})
			if res := orch.Run(deadlineCtx(t)); res[0].Reason != tt.want {
				t.Fatalf("reason = %q, want %q", res[0].Reason, tt.want)
			}
		})
	}
}

// An untyped probe error classifies as reasonOther with the probe's own
// error text as Detail, not the bare reason string "other".
func TestOrchestratorProbeOtherUsesErrorDetail(t *testing.T) {
	t.Parallel()
	orch := New(&Params{
		PG: &fakePG{probe: func(_ context.Context, _ Conn) (int, FailKind, error) {
			return 0, FailNone, errors.New("weird probe failure")
		}},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		DumpDir:     t.TempDir(),
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})

	res := orch.Run(deadlineCtx(t))
	if res[0].Reason != reasonOther {
		t.Fatalf("reason = %q, want other", res[0].Reason)
	}
	if res[0].Detail != "weird probe failure" {
		t.Fatalf("detail = %q, want the probe error text %q", res[0].Detail, "weird probe failure")
	}
}

// With keep=2 and three old copies plus one fresh dump, the two oldest are pruned.
func TestOrchestratorPrunesAfterSuccessfulDump(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := filepath.Join(dir, "h_5432")
	if err := os.MkdirAll(srv, 0o700); err != nil {
		t.Fatal(err)
	}
	old := []string{
		"app.20200101T000000Z.dump",
		"app.20200102T000000Z.dump",
		"app.20200103T000000Z.dump",
	}
	for _, f := range old {
		if err := os.WriteFile(filepath.Join(srv, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	res := dumpOrchestrator(t, dir, 2).Run(deadlineCtx(t))
	if res[0].Reason != ReasonOK {
		t.Fatalf("dump reason = %q, want ok", res[0].Reason)
	}

	for _, gone := range []string{"app.20200101T000000Z.dump", "app.20200102T000000Z.dump"} {
		if _, err := os.Stat(filepath.Join(srv, gone)); !os.IsNotExist(err) {
			t.Errorf("expected %q to be pruned after successful dump, stat err = %v", gone, err)
		}
	}
	for _, keep := range []string{"app.20200103T000000Z.dump", "app.20260615T000000Z.dump"} {
		if _, err := os.Stat(filepath.Join(srv, keep)); err != nil {
			t.Errorf("expected %q to survive prune: %v", keep, err)
		}
	}
}

// keep=1 uses the stable "app.dump" scheme; no prune runs.
func TestOrchestratorKeepOneDoesNotPrune(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := filepath.Join(dir, "h_5432")
	if err := os.MkdirAll(srv, 0o700); err != nil {
		t.Fatal(err)
	}
	old := []string{
		"app.20200101T000000Z.dump",
		"app.20200102T000000Z.dump",
		"app.20200103T000000Z.dump",
	}
	for _, f := range old {
		if err := os.WriteFile(filepath.Join(srv, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	res := dumpOrchestrator(t, dir, 1).Run(deadlineCtx(t))
	if res[0].Reason != ReasonOK {
		t.Fatalf("dump reason = %q, want ok", res[0].Reason)
	}

	for _, f := range old {
		if _, err := os.Stat(filepath.Join(srv, f)); err != nil {
			t.Errorf("keep=1 must not prune timestamped copies; %q was removed: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(srv, "app.dump")); err != nil {
		t.Errorf("keep=1 should write the stable app.dump: %v", err)
	}
}

// A prune that removes at least one copy logs a "pruned old dumps" info line.
func TestOrchestratorLogsPrunedCountWhenRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := filepath.Join(dir, "h_5432")
	if err := os.MkdirAll(srv, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		"app.20200101T000000Z.dump",
		"app.20200102T000000Z.dump",
		"app.20200103T000000Z.dump",
	} {
		if err := os.WriteFile(filepath.Join(srv, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var buf bytes.Buffer
	res := captureOrchestrator(t, dir, 2, &buf).Run(deadlineCtx(t))
	if res[0].Reason != ReasonOK {
		t.Fatalf("dump reason = %q, want ok", res[0].Reason)
	}
	if !strings.Contains(buf.String(), "pruned old dumps") {
		t.Fatalf("expected a 'pruned old dumps' info log when copies were removed, got %q", buf.String())
	}
}

// A prune that removes nothing (copies within the keep window) logs no
// "pruned old dumps" line.
func TestOrchestratorNoPruneLogWhenNothingRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := filepath.Join(dir, "h_5432")
	if err := os.MkdirAll(srv, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srv, "app.20200101T000000Z.dump"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	res := captureOrchestrator(t, dir, 2, &buf).Run(deadlineCtx(t))
	if res[0].Reason != ReasonOK {
		t.Fatalf("dump reason = %q, want ok", res[0].Reason)
	}
	if strings.Contains(buf.String(), "pruned old dumps") {
		t.Fatalf("prune removed nothing; must not log 'pruned old dumps', got %q", buf.String())
	}
}

func TestClamp(t *testing.T) {
	t.Parallel()
	if got := clamp(5, 1, 10); got != 5 {
		t.Errorf("clamp(5, 1, 10) = %d, want 5 (in-range value must pass through)", got)
	}
	if got := clamp(0, 1, 10); got != 1 {
		t.Errorf("clamp(0, 1, 10) = %d, want 1 (below lo clamps to lo)", got)
	}
	if got := clamp(15, 1, 10); got != 10 {
		t.Errorf("clamp(15, 1, 10) = %d, want 10 (above hi clamps to hi)", got)
	}
	// Production always passes lo=1; a non-1 lower bound exercises the lo
	// branch independently of that caller.
	if got := clamp(1, 2, 10); got != 2 {
		t.Errorf("clamp(1, 2, 10) = %d, want 2 (below lo clamps to lo)", got)
	}
}

// A malformed entry is reported under the fixed invalid-entry identity, and a
// duplicate, whose fields all passed validation, under its own.
func TestInvalidResultIdentity(t *testing.T) {
	t.Parallel()

	bad := invalidResult(&spec.DBSpec{Invalid: "entry 1: invalid format"})
	if bad.Host != "<invalid>" || bad.DBName != "<invalid>" || bad.Server() != "<invalid>" || bad.Reason != ReasonInvalid {
		t.Errorf("invalidResult(malformed) = %+v (server %q), want host, db and server <invalid>, reason invalid", bad, bad.Server())
	}

	dup := invalidResult(&spec.DBSpec{Host: "h", Port: 5432, DBName: "named", Invalid: "entry 2: duplicate", Duplicate: true})
	if dup.Host != "h" || dup.DBName != "named" || dup.Server() != "h_5432" || dup.Reason != ReasonDuplicate {
		t.Errorf("invalidResult(duplicate) = %+v (server %q), want its own fields, reason duplicate", dup, dup.Server())
	}
}

func TestLevelFor(t *testing.T) {
	tests := []struct {
		reason Reason
		want   string
	}{
		{reason: ReasonOK, want: "INFO"},
		{reason: ReasonInvalid, want: "WARN"},
		{reason: ReasonDuplicate, want: "WARN"},
		{reason: reasonSkipped, want: "WARN"},
		// A killed dump is a graceful shutdown, not a failure.
		{reason: reasonKilled, want: "WARN"},
		{reason: reasonConnectError, want: "ERROR"},
		{reason: reasonTimeout, want: "ERROR"},
		{reason: ReasonPGError, want: "ERROR"},
		{reason: reasonOther, want: "ERROR"},
		{reason: reasonEmpty, want: "ERROR"},
		{reason: reasonTruncated, want: "ERROR"},
		{reason: reasonAuthError, want: "ERROR"},
		{reason: reasonVersionMismatch, want: "ERROR"},
		{reason: reasonMkdirFailed, want: "ERROR"},
		{reason: reasonRenameFailed, want: "ERROR"},
	}
	for _, tt := range tests {
		if got := levelFor(tt.reason).String(); got != tt.want {
			t.Errorf("levelFor(%q).String() = %q, want %q", tt.reason, got, tt.want)
		}
	}
}

// requireCompletionLine fails the test unless finish() logged msg, so an
// attr-ABSENCE assertion below cannot pass vacuously on a missing record.
func requireCompletionLine(t *testing.T, rec *capture.Recorder, msg string) {
	t.Helper()
	if !rec.Contains(msg) {
		t.Fatalf("no %q record captured; finish() must log its completion line", msg)
	}
}

func finishOrchestrator(logger *slog.Logger) *Orchestrator {
	return New(&Params{PG: &fakePG{}, Logger: logger})
}

// server_version is logged only when the probe resolved a positive major.
func TestFinishServerVersionAttr(t *testing.T) {
	t.Run("logged when the major is positive", func(t *testing.T) {
		logger, rec := capture.New()
		finishOrchestrator(logger).finish(&Result{Host: "h", DBName: "db", Reason: ReasonOK, ServerVersion: 18}, nil)
		got, ok := rec.AttrValue("dump ok", "server_version")
		if !ok {
			t.Fatal("finish omitted server_version for a positive major; want it logged")
		}
		if got != "18" {
			t.Fatalf("server_version = %s, want 18", got)
		}
	})

	t.Run("omitted when the major is zero", func(t *testing.T) {
		logger, rec := capture.New()
		finishOrchestrator(logger).finish(&Result{Host: "h", DBName: "db", Reason: reasonConnectError, ServerVersion: 0, Detail: "connect_error"}, nil)
		requireCompletionLine(t, rec, "dump connect_error")
		if _, ok := rec.AttrValue("dump connect_error", "server_version"); ok {
			t.Fatalf("finish logged server_version for an unknown (zero) major; want it omitted")
		}
	})
}

// detail is logged only for a failure that carries one; a success keeps its
// "ok (N bytes)" detail in the body, not the log line.
func TestFinishDetailAttr(t *testing.T) {
	t.Run("logged for a failure carrying a detail", func(t *testing.T) {
		logger, rec := capture.New()
		finishOrchestrator(logger).finish(&Result{Host: "h", DBName: "db", Reason: ReasonPGError, Detail: "dump failed: boom"}, nil)
		got, ok := rec.AttrValue("dump pg_error", "detail")
		if !ok {
			t.Fatal("finish omitted detail for a failure carrying one; want it logged")
		}
		if got != "dump failed: boom" {
			t.Fatalf("detail = %q, want %q", got, "dump failed: boom")
		}
	})

	t.Run("omitted on success", func(t *testing.T) {
		logger, rec := capture.New()
		finishOrchestrator(logger).finish(&Result{Host: "h", DBName: "db", Reason: ReasonOK, Detail: "ok (5 bytes)"}, nil)
		requireCompletionLine(t, rec, "dump ok")
		if _, ok := rec.AttrValue("dump ok", "detail"); ok {
			t.Fatalf("finish logged detail on success; want it omitted (the ok detail belongs in the body, not the log)")
		}
	})
}

// The diagnostic error is logged only when it differs from Detail, so the
// same text is never recorded twice on one line.
func TestFinishDiagErrAttr(t *testing.T) {
	t.Run("logged when the diagnostic differs from detail", func(t *testing.T) {
		logger, rec := capture.New()
		finishOrchestrator(logger).finish(
			&Result{Host: "h", DBName: "db", Reason: reasonConnectError, Detail: "connect_error"},
			errors.New("dial tcp 10.0.0.1:5432: connect: connection refused"),
		)
		if _, ok := rec.AttrValue("dump connect_error", "err"); !ok {
			t.Fatal("finish omitted err when the probe diagnostic differs from detail; want it logged for the operator")
		}
	})

	t.Run("omitted when the diagnostic equals detail", func(t *testing.T) {
		logger, rec := capture.New()
		finishOrchestrator(logger).finish(
			&Result{Host: "h", DBName: "db", Reason: reasonOther, Detail: "boom"},
			errors.New("boom"),
		)
		requireCompletionLine(t, rec, "dump other")
		if _, ok := rec.AttrValue("dump other", "err"); ok {
			t.Fatalf("finish logged err when the diagnostic equals detail; want it omitted (no duplicate of the same text)")
		}
	})
}

// A tool whose process group outlived its SIGKILL is reported as other, naming
// the tool, even when the run's context ended first, and its error reaches the
// log line.
func TestOrchestratorReportsAToolGroupThatSurvived(t *testing.T) {
	t.Parallel()
	survived := fmt.Errorf("wrapped: %w", scheduler.ErrGroupSurvived)
	tests := []struct {
		pg   func(cancel context.CancelFunc) *fakePG
		tool string
	}{
		{tool: "psql", pg: func(cancel context.CancelFunc) *fakePG {
			return &fakePG{probe: func(context.Context, Conn) (int, FailKind, error) {
				cancel()
				return 0, FailNone, survived
			}}
		}},
		{tool: "pg_dump", pg: func(cancel context.CancelFunc) *fakePG {
			return &fakePG{dump: func(context.Context, Conn, io.Writer) (int, string, error) {
				cancel()
				return 1, "pg_dump exited 1", survived
			}}
		}},
		{tool: "pg_restore", pg: func(cancel context.CancelFunc) *fakePG {
			return &fakePG{verify: func(context.Context, *os.File) error {
				cancel()
				return survived
			}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(deadlineCtx(t))
			defer cancel()
			var buf bytes.Buffer
			orch := captureOrchestrator(t, t.TempDir(), 1, &buf)
			orch.pg = tt.pg(cancel)

			res := orch.Run(ctx)
			want := tt.tool + " left a process that outlived SIGKILL"
			if res[0].Reason != reasonOther || res[0].Detail != want {
				t.Fatalf("result = (%q, %q), want (other, %q)", res[0].Reason, res[0].Detail, want)
			}
			if out := buf.String(); !strings.Contains(out, "dump other") || !strings.Contains(out, scheduler.ErrGroupSurvived.Error()) {
				t.Errorf("log = %q, want a 'dump other' line carrying the survived error", out)
			}
		})
	}
}

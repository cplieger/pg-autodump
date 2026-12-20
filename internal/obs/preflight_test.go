package obs

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/cplieger/pg-autodump/internal/spec"
)

// TestPreflight_runsOnTheCallersContext pins that Preflight runs on the
// caller's context: with client tools that run and a writable DUMP_DIR it
// passes, and once that context has ended it fails, so a stop during start-up
// ends the preflight. Not t.Parallel: it sets PATH.
func TestPreflight_runsOnTheCallersContext(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"pg_dump", "pg_restore", "psql"} {
		body := []byte("#!/bin/sh\nprintf 'fake (PostgreSQL) 18.6\\n'\n")
		if err := os.WriteFile(filepath.Join(bin, name), body, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	specs := spec.Parse("h:5432:db:u")

	if err := Preflight(t.Context(), t.TempDir(), specs); err != nil {
		t.Fatalf("Preflight(live context) = %v, want nil", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Preflight(ctx, t.TempDir(), specs); err == nil {
		t.Error("Preflight(ended context) = nil, want the stop to end it")
	}
}

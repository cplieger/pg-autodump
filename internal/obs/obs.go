// Package obs wires startup observability to pg-autodump's domain: a preflight
// check that gates the boot health verdict and a one-shot run's cycle.
package obs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/pg"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// preflightTimeout is the preflight's deadline: it kills a client --version run
// that outlasts it and keeps the write probe from starting after it. A
// filesystem call already blocked on a stalled mount is not interrupted. Long
// enough for a loaded host, short enough that a wedged client binary cannot
// hold up the boot.
const preflightTimeout = 30 * time.Second

// Preflight reports whether a dump cycle can start at all: the client
// binaries run, the dump directory is writable, and DB_SPECS lists at least one
// entry. Per-host database reachability is the cycle's own per-database
// verdict, not a precondition. It runs on ctx, the caller's stop context, under
// its own deadline (preflightTimeout), so a stop during start-up ends a client
// run and keeps the write probe from starting.
func Preflight(ctx context.Context, dumpDir string, specs []spec.DBSpec) error {
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	if err := pg.BinariesRunnable(ctx); err != nil {
		return err
	}
	if err := dirWritable(ctx, dumpDir); err != nil {
		return err
	}
	if len(specs) == 0 {
		return errEmptySpecs
	}
	return nil
}

var errEmptySpecs = errors.New("DB_SPECS is empty")

// dirWritable confirms dir accepts filesafe's create/write/sync/close/unlink
// ladder with the 0600 mode and the inherited access-control entries every
// dump temp is written with; a leftover probe file is reclaimable by
// dump.ReclaimOrphans. It creates and opens dir as every cycle does
// (dump.CreateDumpDir), so a one-shot run can start on a new folder, and a
// symbolic link or a non-folder at DUMP_DIR fails it as it fails every cycle.
func dirWritable(ctx context.Context, dir string) error {
	root, err := dump.CreateDumpDir(dir)
	if err != nil {
		return fmt.Errorf("DUMP_DIR write probe not attempted: %s", dump.FSFailure(err))
	}
	defer func() { _ = root.Close() }()
	// ProbeWritableInRoot checks ctx once before it creates anything, so this
	// bounds when the probe starts rather than how long a wedged write may take.
	res, err := filesafe.ProbeWritableInRoot(ctx, root, ".", filesafe.WithDataMode(0o600))
	if err != nil {
		return fmt.Errorf("DUMP_DIR write probe not attempted: %s", dump.FSFailure(err))
	}
	return probeVerdict(res)
}

// probeVerdict fails on any stage up to and including Close, stricter than
// ProbeResult.Writable, which accepts a Close failure. A Remove failure only
// warns: a dump commits by rename, never by unlink, and the next cycle's
// ReclaimOrphans reclaims the leftover.
func probeVerdict(res filesafe.ProbeResult) error {
	if res.OK() {
		return nil
	}
	if res.Phase == filesafe.ProbePhaseRemove {
		slog.Warn("DUMP_DIR refuses to remove its writability probe; reclaimed by the stale-temp sweep",
			"setting", "DUMP_DIR", "stage", res.Phase.String(), "reason", dump.FSFailure(res.Err))
		return nil
	}
	return fmt.Errorf("DUMP_DIR failed the write probe at stage %q: %s", res.Phase, dump.FSFailure(res.Err))
}

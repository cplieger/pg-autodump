// Package obs wires startup observability to pg-autodump's domain: a preflight
// check that gates the boot health verdict and a one-shot run's cycle.
package obs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/pg"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// preflightTimeout bounds the whole preflight: the three client --version runs
// plus the write probe. Long enough for a loaded host, short enough that a
// wedged client binary cannot hold up the boot indefinitely.
const preflightTimeout = 30 * time.Second

// Preflight reports whether a dump cycle can start at all: the client
// binaries run, the dump directory is writable, and DB_SPECS lists at least one
// entry. Per-host database reachability is the cycle's own per-database
// verdict, not a precondition. It owns its own deadline: both callers are boot
// gates that run before the process installs its signal handler, so there is
// no caller context to inherit.
func Preflight(dumpDir string, specs []spec.DBSpec) error {
	ctx, cancel := context.WithTimeout(context.Background(), preflightTimeout)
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
// ladder under the owner-only mode every dump temp is written with; a leftover
// probe file is reclaimable by dump.ReclaimOrphans.
func dirWritable(ctx context.Context, dir string) error {
	// ProbeWritable checks ctx once before it creates anything, so this bounds
	// when the probe starts rather than how long a wedged write may take.
	res, err := filesafe.ProbeWritable(ctx, dir, filesafe.WithMode(0o600))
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
	if errors.Is(res.Err, filesafe.ErrModeNotStored) {
		return fmt.Errorf("DUMP_DIR cannot hold an owner-only (0600) dump file; "+
			"check the volume for an inherited ACL or mount option that widens new files: %w",
			filesafe.ErrModeNotStored)
	}
	return fmt.Errorf("DUMP_DIR failed the write probe at stage %q: %s", res.Phase, dump.FSFailure(res.Err))
}

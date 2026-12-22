package dump

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/textsafe"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// maxFolderName bounds a logged folder name at a filesystem's name limit.
const maxFolderName = 255

// reclaimAllOrphans is the maxAge for filesafe.CleanupStaleTempsInRoot while
// no dump can be in flight: the smallest positive age, since a non-positive
// one is refused. A temp dated ahead of the sweep (a clock moved back, a
// restore) waits until its time has passed.
const reclaimAllOrphans = time.Nanosecond

// ReclaimOrphans sweeps dumpDir's root and the server folders of the valid
// entries of specs, never another folder, for regular files of filesafe's
// temp shape dated before the sweep, and logs what it removed and what it
// could not; a stop ends the sweep early. Call it only under the cycle lock,
// so no dump temp is live; another process's temp of that shape there, a
// one-shot's writability probe included, matches too. A missing dumpDir
// sweeps nothing; a refused one, a folder swapped during the open included,
// logs the failure and sweeps nothing.
func ReclaimOrphans(ctx context.Context, dumpDir string, specs []spec.DBSpec, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	if ctx.Err() != nil {
		return
	}
	root, err := openDumpDir(dumpDir)
	if err != nil {
		if !absent(err) {
			log.Warn("stale temp cleanup failed", "setting", "DUMP_DIR", "reason", FSFailure(err))
		}
		return
	}
	defer func() { _ = root.Close() }()
	reclaimOrphans(ctx, root, specs, log)
}

// reclaimOrphans is ReclaimOrphans on root, the DUMP_DIR folder a cycle
// holds. It opens each server folder through openServerDir, so a symbolic
// link there is never followed, and a missing one sweeps nothing;
// SweepResult.Unreadable is not read, since every sweep is flat.
func reclaimOrphans(ctx context.Context, root *os.Root, specs []spec.DBSpec, log *slog.Logger) {
	total, unreclaimed := reclaimDir(ctx, root, "", log)
	for _, server := range serverDirs(specs) {
		removed, failed := reclaimDir(ctx, root, server, log)
		total += removed
		unreclaimed += failed
	}
	if total > 0 {
		log.Info("reclaimed stale temp files", "setting", "DUMP_DIR", "count", total)
	}
	if unreclaimed > 0 {
		log.Warn("stale temp files could not be reclaimed; orphans are accumulating under the dump dir",
			"setting", "DUMP_DIR", "unreclaimed", unreclaimed,
			"remediation", "check ownership and mode on the dump dir and its per-server subdirectories")
	}
}

// serverDirs is the server folder of each valid entry of specs, once each.
func serverDirs(specs []spec.DBSpec) []string {
	var dirs []string
	for i := range specs {
		if specs[i].Invalid != "" {
			continue
		}
		if d := spec.ServerDir(specs[i].Host, specs[i].Port); !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// reclaimDir sweeps root's entry folder, root itself for "", and answers the
// stale temps it removed and those it found but could not check or remove. A
// folder that does not exist sweeps nothing in silence. A context ended at
// entry skips the open; a stop during the walk ends it with the counts so far,
// also in silence. folder is logged through textsafe.
func reclaimDir(ctx context.Context, root *os.Root, folder string, log *slog.Logger) (removed, unreclaimed int) {
	if ctx.Err() != nil {
		return 0, 0
	}
	dir := root
	var err error
	if folder != "" {
		if dir, err = openServerDir(root, folder); err != nil {
			if !absent(err) {
				logReclaimFailure(log, folder, err)
			}
			return 0, 0
		}
		defer func() { _ = dir.Close() }()
	}
	res, err := cleanupStaleTemps(ctx, dir, reclaimAllOrphans)
	if stopped := ctx.Err() != nil && errors.Is(err, ctx.Err()); err != nil && !stopped {
		logReclaimFailure(log, folder, err)
	}
	return res.Removed, res.Failed
}

// cleanupStaleTemps is the sweep, a seam so a test can end the context after
// the walk has returned.
var cleanupStaleTemps = filesafe.CleanupStaleTempsInRoot

func logReclaimFailure(log *slog.Logger, folder string, err error) {
	attrs := []any{"setting", "DUMP_DIR"}
	if folder != "" {
		attrs = append(attrs, "server", textsafe.SanitizeSingleLineBounded(folder, maxFolderName))
	}
	log.Warn("stale temp cleanup failed", append(attrs, "reason", FSFailure(err))...)
}

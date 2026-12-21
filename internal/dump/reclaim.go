package dump

import (
	"context"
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

// reclaimAllOrphans is the maxAge for filesafe.CleanupStaleTemps when every
// leftover temp is known to be an orphan: the smallest positive age, since
// CleanupStaleTemps refuses a non-positive one, so every matching temp the
// sweep finds is older than it and is reaped.
const reclaimAllOrphans = time.Nanosecond

// ReclaimOrphans removes filesafe's own crash-orphaned temps
// (".atomicfile-<digits>.tmp" regular files) from dumpDir and from the server
// folder of each entry of specs, and logs what it reclaimed and what it could
// not. No other folder in dumpDir is swept. Call it only while no dump can be
// in flight (the cycle lock held), so none of pg-autodump's own temps is live;
// another program's temp of the same shape in those folders matches too (the
// docs reserve the shape there). A dumpDir that does not exist sweeps
// nothing; one openDumpDir refuses, a folder swapped during the open
// included, logs the failure and sweeps nothing.
func ReclaimOrphans(ctx context.Context, dumpDir string, specs []spec.DBSpec, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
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

// reclaimDir sweeps root's entry folder, root itself for "", and answers what
// it removed and what it saw but could not unlink. A folder that does not
// exist sweeps nothing in silence. folder is logged through textsafe.
func reclaimDir(ctx context.Context, root *os.Root, folder string, log *slog.Logger) (removed, unreclaimed int) {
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
	res, err := filesafe.CleanupStaleTempsInRoot(ctx, dir, reclaimAllOrphans)
	if err != nil {
		logReclaimFailure(log, folder, err)
	}
	return res.Removed, res.Failed
}

func logReclaimFailure(log *slog.Logger, folder string, err error) {
	attrs := []any{"setting", "DUMP_DIR"}
	if folder != "" {
		attrs = append(attrs, "server", textsafe.SanitizeSingleLineBounded(folder, maxFolderName))
	}
	log.Warn("stale temp cleanup failed", append(attrs, "reason", FSFailure(err))...)
}

package dump

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/textsafe"
)

// maxFolderName bounds a logged folder name at a filesystem's name limit.
const maxFolderName = 255

// reclaimAllOrphans is the maxAge for filesafe.CleanupStaleTemps when every
// leftover temp is known to be an orphan: the smallest positive age reaps
// them all, and CleanupStaleTemps refuses a non-positive age.
const reclaimAllOrphans = time.Nanosecond

// ReclaimOrphans removes filesafe's own crash-orphaned temps
// (".atomicfile-<digits>.tmp" regular files) from dumpDir and each folder
// directly in it, and logs what it reclaimed and what it could not. Call it
// only while no dump can be in flight (the cycle lock held), because every
// temp it sees is then an orphan. A dumpDir that does not exist sweeps
// nothing; one OpenDumpDir refuses logs the failure and sweeps nothing.
func ReclaimOrphans(ctx context.Context, dumpDir string, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	root, err := OpenDumpDir(dumpDir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Warn("stale temp cleanup failed", "setting", "DUMP_DIR", "reason", FSFailure(err))
		}
		return
	}
	defer func() { _ = root.Close() }()
	reclaimOrphans(ctx, root, log)
}

// reclaimOrphans is ReclaimOrphans on root, the DUMP_DIR folder a cycle
// holds. It sweeps each server folder through openServerDir, so a symbolic
// link in DUMP_DIR is never followed; SweepResult.Unreadable is not read,
// since every sweep is flat.
func reclaimOrphans(ctx context.Context, root *os.Root, log *slog.Logger) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		log.Warn("stale temp cleanup failed", "setting", "DUMP_DIR", "reason", FSFailure(err))
		return
	}
	total, unreclaimed := reclaimDir(ctx, root, "", log)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		removed, failed := reclaimDir(ctx, root, e.Name(), log)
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

// reclaimDir sweeps root's entry folder, root itself for "", and answers what
// it removed and what it saw but could not unlink. folder comes from the
// disk, so it is logged through textsafe.
func reclaimDir(ctx context.Context, root *os.Root, folder string, log *slog.Logger) (removed, unreclaimed int) {
	dir := root
	var err error
	if folder != "" {
		if dir, err = openServerDir(root, folder); err != nil {
			logReclaimFailure(log, folder, err)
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

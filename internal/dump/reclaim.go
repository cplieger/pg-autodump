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

// reclaimAllOrphans is the maxAge for filesafe.CleanupStaleTempsInRoot while
// no dump can be in flight: the smallest positive age, since a non-positive
// one is refused. A temp dated ahead of the sweep (a clock moved back, a
// restore) waits until its time has passed.
const reclaimAllOrphans = time.Nanosecond

// ReclaimOrphans sweeps dumpDir's root and the server folders of the valid
// entries of specs, never another folder, for regular files of filesafe's
// temp shape dated before the sweep, and logs what it removed and what it
// could not (sweep.report); a stop ends the sweep early. Call it only under
// the cycle lock, so no dump temp is live; another process's temp of that
// shape there, a one-shot's writability probe included, matches too. A
// missing dumpDir sweeps nothing; a refused one, a folder swapped during the
// open included, sweeps nothing and is reported as a failure.
func ReclaimOrphans(ctx context.Context, dumpDir string, specs []spec.DBSpec, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	if ctx.Err() != nil {
		return
	}
	var sw sweep
	defer sw.report(ctx, log)
	root, err := openDumpDir(dumpDir)
	if err != nil {
		if !absent(err) {
			sw.fail("", err)
		}
		return
	}
	defer func() { _ = root.Close() }()
	sw.folders(ctx, root, specs)
}

// reclaimOrphans is ReclaimOrphans on root, the DUMP_DIR folder a cycle
// holds.
func reclaimOrphans(ctx context.Context, root *os.Root, specs []spec.DBSpec, log *slog.Logger) {
	var sw sweep
	sw.folders(ctx, root, specs)
	sw.report(ctx, log)
}

// sweep collects one stale-temp sweep's outcome, so that it is logged once,
// after the walks, by report.
type sweep struct {
	failures    []sweepFailure
	removed     int
	unreclaimed int
}

// sweepFailure is a folder the sweep could not open or walk, "" for
// DUMP_DIR's root.
type sweepFailure struct {
	err    error
	folder string
}

func (s *sweep) fail(folder string, err error) {
	s.failures = append(s.failures, sweepFailure{folder: folder, err: err})
}

// folders sweeps root and the server folder of each valid entry of specs. It
// opens each server folder through openServerDir, so a symbolic link there is
// never followed, and a missing one sweeps nothing; SweepResult.Unreadable is
// not read, since every sweep is flat.
func (s *sweep) folders(ctx context.Context, root *os.Root, specs []spec.DBSpec) {
	s.dir(ctx, root, "")
	for _, server := range serverDirs(specs) {
		s.dir(ctx, root, server)
	}
}

// dir sweeps root's entry folder, root itself for "", and counts the stale
// temps it removed and those it found but could not check or remove. A folder
// that does not exist sweeps nothing. A context ended at entry skips the
// open; a stop during the walk ends it with the counts so far.
func (s *sweep) dir(ctx context.Context, root *os.Root, folder string) {
	if ctx.Err() != nil {
		return
	}
	dir := root
	if folder != "" {
		held, err := openServerDir(root, folder)
		if err != nil {
			if !absent(err) {
				s.fail(folder, err)
			}
			return
		}
		defer func() { _ = held.Close() }()
		dir = held
	}
	res, err := cleanupStaleTemps(ctx, dir, reclaimAllOrphans)
	s.removed += res.Removed
	s.unreclaimed += res.Failed
	if err != nil {
		s.fail(folder, err)
	}
}

// report logs the sweep once, checking ctx a single time after the walks: a
// live sweep logs each failed folder, the count it removed and the count it
// could not remove, in that order; a stopped one logs only the count it
// removed, since a failure under a stop may be the stop's. A folder is logged
// through textsafe.
func (s *sweep) report(ctx context.Context, log *slog.Logger) {
	live := ctx.Err() == nil
	if live {
		for _, f := range s.failures {
			logReclaimFailure(log, f.folder, f.err)
		}
	}
	if s.removed > 0 {
		log.Info("reclaimed stale temp files", "setting", "DUMP_DIR", "count", s.removed)
	}
	if live && s.unreclaimed > 0 {
		log.Warn("stale temp files could not be reclaimed; orphans are accumulating under the dump dir",
			"setting", "DUMP_DIR", "unreclaimed", s.unreclaimed,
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

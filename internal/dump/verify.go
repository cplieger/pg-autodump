package dump

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// dumpTimeFormat is the UTC timestamp embedded in retained dump filenames. It
// is fixed-width and lexically sortable, so sorting names sorts by time.
const dumpTimeFormat = "20060102T150405Z"

// dumpFileName returns the artifact name for a database. With keep <= 1 it is
// the stable "<dbname>.dump" (overwritten each run), so external
// collectors that expect a fixed path are unaffected. With keep > 1 each run
// writes a distinct "<dbname>.<UTC>.dump" so pruneOldDumps can retain the N
// newest.
func dumpFileName(dbname string, keep int, t time.Time) string {
	if keep <= 1 {
		return dbname + ".dump"
	}
	return dbname + "." + t.UTC().Format(dumpTimeFormat) + ".dump"
}

// pruneOldDumps keeps the newest keep timestamped dumps for dbname in dir and
// removes the rest, returning the number removed. It matches only
// "<dbname>.<ts>.dump" files, never the bare "<dbname>.dump" a keep<=1 run
// writes, so switching keep down never deletes the stable file out from
// under a collector. Best-effort: a remove error is returned for logging but
// does not undo the prior removals.
func pruneOldDumps(dir, dbname string, keep int) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	names := timestampedDumpNames(entries, dbname)
	if len(names) <= keep {
		return 0, nil
	}
	slices.Sort(names) // ascending == oldest-first (timestamp format is lexically sortable)
	return removeDumps(dir, names[:len(names)-keep])
}

// timestampedDumpNames returns the names of dbname's kept dumps in entries
// other than the bare stable "<dbname>.dump": the "<dbname>.<ts>.dump" ones.
func timestampedDumpNames(entries []os.DirEntry, dbname string) []string {
	bare := dbname + ".dump"
	var names []string
	for _, e := range entries {
		if n := e.Name(); n != bare && isKeptDump(e, dbname) {
			names = append(names, n)
		}
	}
	return names
}

// isKeptDump reports whether e is a file a run writes for dbname: a regular
// file named "<dbname>.dump" or "<dbname>.<ts>.dump", with ts exactly as
// dumpTimeFormat writes it. Retention, the reach report and the newest-dump
// metrics read only these files, so an operator's renamed copy, a symlink or
// any other entry in the server folder is never pruned, judged or reported.
func isKeptDump(e os.DirEntry, dbname string) bool {
	if !e.Type().IsRegular() {
		return false
	}
	n := e.Name()
	if n == dbname+".dump" {
		return true
	}
	rest, ok := strings.CutPrefix(n, dbname+".")
	if !ok {
		return false
	}
	ts, ok := strings.CutSuffix(rest, ".dump")
	return ok && isDumpTime(ts)
}

// isDumpTime reports whether ts is a dumpTimeFormat timestamp as written.
func isDumpTime(ts string) bool {
	t, err := time.Parse(dumpTimeFormat, ts)
	return err == nil && t.Format(dumpTimeFormat) == ts
}

// NewestDump returns the file info of the newest of s's kept dumps under
// dumpDir (isKeptDump), the stable "<dbname>.dump" or a retained timestamped
// one, by modification time; found is false when there is none. A run commits
// only a verified dump under those names.
func NewestDump(dumpDir string, s *spec.DBSpec) (newest fs.FileInfo, found bool, err error) {
	entries, err := os.ReadDir(filepath.Join(dumpDir, spec.ServerDir(s.Host, s.Port)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	for _, e := range entries {
		if !isKeptDump(e, s.DBName) {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) { // pruned since ReadDir
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if info.Mode().IsRegular() && (!found || info.ModTime().After(newest.ModTime())) {
			newest, found = info, true
		}
	}
	return newest, found, nil
}

// removeDumps deletes each named file under dir, returning the number
// removed and the first remove error. Best-effort: does not stop the loop or
// undo prior removals.
func removeDumps(dir string, names []string) (int, error) {
	removed := 0
	var firstErr error
	for _, n := range names {
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}

// stageAndReplace is the load-bearing verify-before-replace invariant. It
// streams a network pg_dump into a temp file in dir (via filesafe, so the
// temp shares dir's filesystem and the replace is an atomic rename), verifies
// the result locally, and only then commits to fileName. On any failure it
// discards the temp and leaves any existing file untouched: a ctx
// cancellation always wins over the gate's own failure (timeout/killed), and
// only a clean pg_dump exit, non-empty file, and readable TOC reach Commit.
// The temp asks for 0600 and removes none of the entries it inherits.
func stageAndReplace(ctx context.Context, p PGTool, dir, fileName string, c Conn) Result {
	target := filepath.Join(dir, fileName)

	pending, err := filesafe.NewPendingFile(ctx, target, filesafe.WithDataMode(0o600))
	if err != nil {
		// A target occupied by a directory, FIFO, device, or socket is
		// refused here rather than at Commit; the prior dump is intact and
		// this classifies as rename_failed, not a generic temp-create fault
		// (reasonOther would misname the destination problem as a temp one).
		if errors.Is(err, filesafe.ErrNotRegular) {
			return Result{Reason: reasonRenameFailed, Detail: replaceFailedDetail, cause: err}
		}
		// A ctx cancel/deadline at temp-create time is killed/timeout, not a
		// generic fault; abortOr mirrors the VerifyTOC/Commit gates so every
		// gate classifies a cancellation uniformly.
		return abortOr(ctx, &Result{Reason: reasonOther, Detail: "cannot create temp file: " + err.Error()})
	}
	committed := false
	defer func() {
		if !committed {
			_ = pending.Cleanup()
		}
	}()

	exitCode, diagnosis, dumpErr := p.Dump(ctx, c, pending.File)

	if errors.Is(dumpErr, scheduler.ErrGroupSurvived) {
		return survivedResult("pg_dump", dumpErr)
	}
	if isCtxErr(dumpErr) {
		return ctxAbortResult(dumpErr)
	}
	if dumpErr != nil && exitCode == 0 {
		return Result{Reason: reasonOther, Detail: dumpErr.Error()}
	}
	if exitCode != 0 {
		return Result{Reason: ReasonPGError, Detail: "dump failed: " + diagnosis}
	}

	info, statErr := os.Stat(pending.Name())
	if statErr != nil {
		return Result{Reason: reasonOther, Detail: "stat temp file: " + statErr.Error()}
	}
	size := info.Size()
	if size == 0 {
		return Result{Reason: reasonEmpty, Detail: "dump produced an empty file"}
	}

	if err := p.VerifyTOC(ctx, pending.Name()); err != nil {
		return verifyFailed(err)
	}

	published, commitErr := pending.Commit(ctx)
	if commitErr != nil {
		return abortOr(ctx, &Result{Reason: reasonRenameFailed, Detail: replaceFailedDetail, cause: commitErr})
	}
	committed = true

	return Result{Reason: ReasonOK, Bytes: size, Detail: fmt.Sprintf("ok (%d bytes)", size), reach: published.Reach}
}

func verifyFailed(err error) Result {
	if errors.Is(err, scheduler.ErrGroupSurvived) {
		return survivedResult("pg_restore", err)
	}
	if isCtxErr(err) {
		return ctxAbortResult(err)
	}
	return Result{Reason: reasonTruncated, Detail: "pg_restore --list failed (TOC unreadable): " + err.Error()}
}

// isCtxErr reports whether a PGTool error says the context's end stopped the
// tool. A context that ended after the tool exited is not in it, so a finished
// archive is not discarded as timeout or killed.
func isCtxErr(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// replaceFailedDetail is a rename_failed result's Detail; the cause stays in
// the log, because its text names the dump's path under DUMP_DIR.
const replaceFailedDetail = "DUMP_DIR: cannot replace the dump file (a folder or special file may hold its name); " +
	"the previous dump is kept"

// ctxAbortResult builds the Result for a context cancellation/deadline
// detected at a stageAndReplace gate, so every gate classifies a cancelled
// run uniformly as killed/timeout.
func ctxAbortResult(ctxErr error) Result {
	reason := classify(0, ctxErr, FailNone)
	return Result{Reason: reason, Detail: string(reason)}
}

// abortOr returns a ctx-abort Result when ctx has been cancelled or has
// expired, otherwise the supplied fallback Result. Collapses the shared
// "cancellation wins over the operation-specific failure" branch at the
// temp-create and commit gates.
func abortOr(ctx context.Context, fallback *Result) Result {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxAbortResult(ctxErr)
	}
	return *fallback
}

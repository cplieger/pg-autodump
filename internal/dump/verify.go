package dump

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// dumpTimeFormat is the UTC time in a timestamped dump's name: fixed-width, so
// a database's names sort as their times do.
const dumpTimeFormat = "20060102T150405Z"

// clockBehindMsg is the WARN of a run that finds one of the database's own
// timestamped dumps dated later than the run's start.
const clockBehindMsg = "dump.retention.clock_behind"

// errNoDumpName refuses a timestamped dump whose name would fall outside the
// years 0000 to 9999 that dumpTimeFormat holds, so retention could not read it.
var errNoDumpName = errors.New("DUMP_DIR: the next dump name would be dated outside the years 0000 to 9999 " +
	"that the name format holds; this database was not dumped and its dumps are untouched")

// nextDumpName returns the name a run publishes for dbname in dir: with keep
// <= 1 the stable "<dbname>.dump", else "<dbname>.<ts>.dump" with ts the
// first second from start's that no entry of dir holds. aheadSecs is how far
// the latest dump the container user owns is dated after start's second
// (keptDumps), 0 when none is, as on a mount that gives every file another
// uid. A folder it cannot list names nothing.
func nextDumpName(dir *os.Root, dbname string, keep int, start time.Time) (name string, aheadSecs int64, err error) {
	if keep <= 1 {
		return dbname + ".dump", 0, nil
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return "", 0, err
	}
	t := start.UTC().Truncate(time.Second)
	kept := keptDumps(entries, dbname, t, containerUID)
	if len(kept.ahead) > 0 {
		aheadSecs = kept.latestAhead.Unix() - t.Unix()
	}
	taken := make(map[string]bool, len(entries))
	for _, e := range entries {
		taken[e.Name()] = true
	}
	for name = dumpNameAt(dbname, t); taken[name]; name = dumpNameAt(dbname, t) {
		t = t.Add(time.Second)
	}
	if _, ok := nameTime(name, dbname); !ok {
		return "", 0, errNoDumpName
	}
	return name, aheadSecs, nil
}

func dumpNameAt(dbname string, t time.Time) string {
	return dbname + "." + t.Format(dumpTimeFormat) + ".dump"
}

// dumpSet is dbname's timestamped dumps in one listing of a server folder:
// regular files one uid owns, named "<dbname>.<ts>.dump", never the bare
// "<dbname>.dump".
type dumpSet struct {
	latestAhead time.Time // the latest time in ahead
	counted     []string  // dated at or before now: the dumps retention counts
	ahead       []string  // dated after now: kept and not counted
}

// keptDumps keeps dbname's timestamped dumps in entries whose file the uid
// owner owns, and partitions them by the time in their names: a name dated
// after now is kept and not counted, so a clock that went back neither stops a
// database's dumps nor makes retention prune the dumps written since.
func keptDumps(entries []os.DirEntry, dbname string, now time.Time, owner uint32) dumpSet {
	var set dumpSet
	for _, e := range entries {
		t, ok := nameTime(e.Name(), dbname)
		if !ok || !ownedBy(e, owner) {
			continue
		}
		if !t.After(now) {
			set.counted = append(set.counted, e.Name())
			continue
		}
		set.ahead = append(set.ahead, e.Name())
		if t.After(set.latestAhead) {
			set.latestAhead = t
		}
	}
	return set
}

// pruneOldDumps removes the oldest of dbname's counted dumps in dir
// (keptDumps, for owner, the uid published belongs to) beyond keep slots and
// returns the number removed. published, the dump the run that started at
// start just wrote, takes a slot only when it is counted itself; when it is
// not listed, nothing is pruned. The bare "<dbname>.dump" never counts. A
// remove error is returned for logging and does not undo prior removals.
func pruneOldDumps(dir *os.Root, dbname string, keep int, published string, owner uint32, start time.Time) (int, error) {
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return 0, err
	}
	set := keptDumps(entries, dbname, start.UTC().Truncate(time.Second), owner)
	names, slots := set.counted, keep
	if i := slices.Index(names, published); i >= 0 {
		names, slots = slices.Delete(names, i, i+1), keep-1
	} else if !slices.Contains(set.ahead, published) {
		return 0, fmt.Errorf("the dump just written: %w", fs.ErrNotExist)
	}
	if len(names) <= slots {
		return 0, nil
	}
	slices.Sort(names)
	return removeDumps(dir, names[:len(names)-slots])
}

// isKeptDump reports whether e is a regular file named "<dbname>.dump" or
// "<dbname>.<ts>.dump", with ts exactly as dumpTimeFormat writes it. It
// judges the entry's type and name only: a symlink or any other entry never
// counts, and neither does a file under another name, whoever owns it, since
// a mount may give every dump another uid.
func isKeptDump(e os.DirEntry, dbname string) bool {
	if !e.Type().IsRegular() {
		return false
	}
	if e.Name() == dbname+".dump" {
		return true
	}
	_, ok := nameTime(e.Name(), dbname)
	return ok
}

// nameTime returns the time in name when it is "<dbname>.<ts>.dump" with ts
// exactly as dumpTimeFormat writes it; ok is false for any other name.
func nameTime(name, dbname string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(name, dbname+".")
	if !ok {
		return time.Time{}, false
	}
	ts, ok := strings.CutSuffix(rest, ".dump")
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(dumpTimeFormat, ts)
	return t, err == nil && t.Format(dumpTimeFormat) == ts
}

// NewestDump returns the file info of the newest of s's kept dumps under
// dumpDir (isKeptDump) by modification time, found false when there is none
// or dumpDir or the server folder does not exist. It reads through
// openDumpDir and openServerDir, so a symbolic link at either fails the read.
// A file dated after now ranks below every file dated at or before now, so a
// time written while the clock ran ahead cannot hide later dumps; a tie goes
// to the name that sorts last. A run commits only a verified dump under those
// names.
func NewestDump(dumpDir string, s *spec.DBSpec, now time.Time) (newest fs.FileInfo, found bool, err error) {
	root, err := openDumpDir(dumpDir)
	if absent(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = root.Close() }()
	dir, err := openServerDir(root, spec.ServerDir(s.Host, s.Port))
	if absent(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = dir.Close() }()
	return newestIn(dir, s.DBName, now)
}

// newestIn is NewestDump for db's kept dumps in dir, a server folder's root.
func newestIn(dir *os.Root, db string, now time.Time) (newest fs.FileInfo, found bool, err error) {
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return nil, false, err
	}
	for _, e := range entries {
		if !isKeptDump(e, db) {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) { // pruned since ReadDir
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if info.Mode().IsRegular() && (!found || newerDump(info, newest, now)) {
			newest, found = info, true
		}
	}
	return newest, found, nil
}

// absent reports whether err confirms that nothing is at the path: a swap
// seen during the open (filesafe.ErrRaced) is a failed read, not absence.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) && !errors.Is(err, filesafe.ErrRaced)
}

// newerDump reports whether a, listed after b, ranks above it: by
// modification time, with every file dated after now below every file dated
// at or before it, and a on a tie.
func newerDump(a, b fs.FileInfo, now time.Time) bool {
	if aAhead, bAhead := a.ModTime().After(now), b.ModTime().After(now); aAhead != bAhead {
		return bAhead
	}
	return !a.ModTime().Before(b.ModTime())
}

// removeDumps deletes each named regular file in root
// (filesafe.RemoveFileInRoot), returning the number removed and the first
// remove error. Best-effort: does not stop the loop or undo prior removals.
func removeDumps(root *os.Root, names []string) (int, error) {
	removed := 0
	var firstErr error
	for _, n := range names {
		err := filesafe.RemoveFileInRoot(root, n)
		if errors.Is(err, fs.ErrNotExist) { // removed meanwhile by someone else
			continue
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}

// stageAndReplace is the load-bearing verify-before-replace invariant: it
// streams a pg_dump into a temp in dir, the server folder's root, requested
// at mode 0600, verifies that same open file, and only then commits it to
// fileName by an atomic rename, so a failure before the rename leaves any
// existing file untouched; a failed rename may or may not have taken effect.
// An ok result carries the uid the file belongs to.
func stageAndReplace(ctx context.Context, p PGTool, dir *os.Root, fileName string, c Conn) Result {
	pending, err := filesafe.NewPendingFileInRoot(ctx, dir, fileName, filesafe.WithDataMode(0o600))
	if err != nil {
		// A target occupied by a directory, symbolic link, FIFO, device, or
		// socket is refused here rather than at Commit; the prior dump is
		// intact and this classifies as rename_failed, not a generic
		// temp-create fault (reasonOther would misname the destination
		// problem as a temp one).
		if errors.Is(err, filesafe.ErrNotRegular) || errors.Is(err, filesafe.ErrSymlinkTarget) {
			return Result{Reason: reasonRenameFailed, Detail: replaceFailedDetail, cause: err}
		}
		// A ctx cancel/deadline at temp-create time is killed/timeout, not a
		// generic fault, as at the commit gate (abortOr).
		return abortOr(ctx, &Result{Reason: reasonOther, Detail: "cannot create temp file: " + FSFailure(err), cause: err})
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

	info, statErr := pending.Stat()
	if statErr != nil {
		return Result{Reason: reasonOther, Detail: "stat temp file: " + FSFailure(statErr), cause: filesafe.ReduceOSError(statErr)}
	}
	owner, _ := fileOwner(info)
	size := info.Size()
	if size == 0 {
		return Result{Reason: reasonEmpty, Detail: "dump produced an empty file"}
	}

	if err := p.VerifyTOC(ctx, pending.File); err != nil {
		return verifyFailed(err)
	}

	if _, err := pending.Commit(ctx); err != nil {
		return commitFailed(ctx, err)
	}
	committed = true

	return Result{Reason: ReasonOK, Bytes: size, Detail: fmt.Sprintf("ok (%d bytes)", size), owner: owner}
}

// verifyFailed classifies a VerifyTOC error: truncated only for an archive
// pg_restore read and refused (ErrUnreadableArchive); a check that could not
// run is other.
func verifyFailed(err error) Result {
	switch {
	case errors.Is(err, scheduler.ErrGroupSurvived):
		return survivedResult("pg_restore", err)
	case isCtxErr(err):
		return ctxAbortResult(err)
	case errors.Is(err, ErrUnreadableArchive):
		return Result{Reason: reasonTruncated, Detail: err.Error()}
	}
	return Result{Reason: reasonOther, Detail: "archive check failed: " + err.Error()}
}

// isCtxErr reports whether a PGTool error says the context's end stopped the
// tool. A context that ended after the tool exited is not in it, so a finished
// archive is not discarded as timeout or killed.
func isCtxErr(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// replaceFailedDetail is the Detail of a rename_failed result refused at the
// dump's name before staging, a fixed text; the cause goes only to the
// result's log line, as its err attribute.
const replaceFailedDetail = "DUMP_DIR: cannot replace the dump file (a folder or special file may hold its name); " +
	"the previous dump is kept"

// commitFailed classifies a Commit error by the phase that failed. A failed
// rename may still have taken effect (an NFS reply lost, for one), so it wins
// over the context, and its text promises neither outcome. An earlier failure
// left the dump's name as it was, and a stop wins over it (abortOr).
func commitFailed(ctx context.Context, err error) Result {
	if we, ok := errors.AsType[*filesafe.WriteError](err); ok && we.Phase == filesafe.PhaseRename {
		return Result{Reason: reasonRenameFailed, Detail: renameFailedDetail, cause: err}
	}
	detail := "DUMP_DIR: cannot finish the dump file (" + FSFailure(err) + "); the previous dump is kept"
	return abortOr(ctx, &Result{Reason: reasonOther, Detail: detail, cause: err})
}

// renameFailedDetail is commitFailed's text for a failed rename.
const renameFailedDetail = "DUMP_DIR: the dump file's rename failed (a folder or special file may hold its name); " +
	"the previous dump is kept unless the rename took effect"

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
// temp-create gate and for a commit failure before the rename.
func abortOr(ctx context.Context, fallback *Result) Result {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxAbortResult(ctxErr)
	}
	return *fallback
}

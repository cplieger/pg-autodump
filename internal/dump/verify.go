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

// dumpTimeFormat is the UTC time in a timestamped dump's name. It is
// fixed-width and lexically sortable, and nextDumpName dates each new name
// after every existing one, so a database's last name is its newest dump.
const dumpTimeFormat = "20060102T150405Z"

// clockBehindMsg is the WARN of a run whose dump is named after a matching
// timestamped entry dated later than the run's start.
const clockBehindMsg = "dump.retention.clock_behind"

// errNoDumpName refuses a timestamped dump whose name would fall outside the
// years 0000 to 9999 that dumpTimeFormat holds, so retention could not read it.
var errNoDumpName = errors.New("DUMP_DIR: the next dump name would be dated outside the years 0000 to 9999 " +
	"that the name format holds; this database was not dumped and its dumps are untouched")

// nextDumpName returns the name a run publishes for dbname in dir. With keep
// <= 1 it is the stable "<dbname>.dump", overwritten each run, so a collector
// that expects a fixed path is unaffected. Otherwise it is "<dbname>.<ts>.dump"
// with ts the later of start, to the second, and one second after every entry
// of dir named like one of dbname's timestamped dumps, of any type, so the new
// name sorts after every existing one and never meets an entry; aheadSecs is
// how far the latest such entry is dated after start's second. A folder it
// cannot list names nothing, since no order is known without the listing.
func nextDumpName(dir, dbname string, keep int, start time.Time) (name string, aheadSecs int64, err error) {
	if keep <= 1 {
		return dbname + ".dump", 0, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", 0, err
	}
	t := start.UTC().Truncate(time.Second)
	if latest, ok := latestNameTime(entries, dbname); ok && !latest.Before(t) {
		aheadSecs, t = latest.Unix()-t.Unix(), latest.Add(time.Second)
	}
	name = dbname + "." + t.Format(dumpTimeFormat) + ".dump"
	if _, ok := nameTime(name, dbname); !ok {
		return "", 0, errNoDumpName
	}
	return name, aheadSecs, nil
}

// latestNameTime is the latest time in the names of the entries named
// "<dbname>.<ts>.dump", of any type; ok is false when there is none.
func latestNameTime(entries []os.DirEntry, dbname string) (latest time.Time, ok bool) {
	for _, e := range entries {
		if t, valid := nameTime(e.Name(), dbname); valid && (!ok || t.After(latest)) {
			latest, ok = t, true
		}
	}
	return latest, ok
}

// pruneOldDumps keeps published, the dump the run just wrote, and the newest
// keep-1 other "<dbname>.<ts>.dump" files in dir, removes the rest and returns
// the number removed; the bare "<dbname>.dump" never counts, so switching keep
// down never deletes a collector's stable file. It lists and removes by name
// through one handle on dir, so an entry put under a listed name before its
// removal is removed in its place, and it prunes nothing when published is not
// in the listing, as when the folder was replaced after the write. Best-effort:
// a remove error is returned for logging but does not undo the prior removals.
func pruneOldDumps(dir, dbname string, keep int, published string) (int, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, err
	}
	names := timestampedDumpNames(entries, dbname)
	i := slices.Index(names, published)
	if i < 0 {
		return 0, fmt.Errorf("the dump just written: %w", fs.ErrNotExist)
	}
	names = slices.Delete(names, i, i+1)
	if len(names) < keep {
		return 0, nil
	}
	slices.Sort(names) // nextDumpName names each dump after the ones before it
	return removeDumps(root, names[:len(names)-(keep-1)])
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
// metrics read only the entries a listing shows as these files, so an
// operator's renamed copy, a symlink or any other entry is never pruned,
// judged or reported.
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

// NewestDump returns the file info of s's latest kept dump under dumpDir
// (isKeptDump): with keep above 1 the timestamped one whose name sorts last,
// the order nextDumpName gives whatever the file times say, else the stable
// "<dbname>.dump", and the other mode's file only when the mode's own is
// missing. found is false when there is none. A run commits only a verified
// dump under those names.
func NewestDump(dumpDir string, s *spec.DBSpec, keep int) (newest fs.FileInfo, found bool, err error) {
	entries, err := os.ReadDir(filepath.Join(dumpDir, spec.ServerDir(s.Host, s.Port)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var stable, stamped []os.DirEntry
	for _, e := range slices.Backward(entries) { // ReadDir sorts by name: the last name first
		switch {
		case !isKeptDump(e, s.DBName):
		case e.Name() == s.DBName+".dump":
			stable = append(stable, e)
		default:
			stamped = append(stamped, e)
		}
	}
	order := slices.Concat(stamped, stable)
	if keep <= 1 {
		order = slices.Concat(stable, stamped)
	}
	for _, e := range order {
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) { // pruned since ReadDir
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if info.Mode().IsRegular() {
			return info, true, nil
		}
	}
	return nil, false, nil
}

// removeDumps deletes each named file in root, returning the number removed
// and the first remove error. Best-effort: does not stop the loop or undo
// prior removals.
func removeDumps(root *os.Root, names []string) (int, error) {
	removed := 0
	var firstErr error
	for _, n := range names {
		if err := root.Remove(n); err != nil {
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

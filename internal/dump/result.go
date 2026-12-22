package dump

import (
	"context"
	"errors"
	"io"
	"os"
	"time"
)

// Conn is the network coordinates of one database. It carries no password:
// libpq resolves credentials from .pgpass keyed on host:port:dbname:user.
type Conn struct {
	Host   string
	DBName string
	User   string
	Port   int
}

// FailKind is a typed classification the pg boundary returns from Probe (and
// from a connection-phase Dump failure) so the orchestrator can map a failure
// to a Reason structurally, never by substring-matching stderr.
type FailKind int

const (
	// FailNone means no boundary-classified failure occurred.
	FailNone FailKind = iota
	// FailConnect means the host was unreachable or refused the connection.
	FailConnect
	// FailAuth means authentication failed (bad/missing .pgpass entry or role).
	FailAuth
	// FailVersion means the client pg_dump major is older than the server major.
	FailVersion
)

// PGTool is the external boundary the orchestrator depends on. The concrete
// implementation lives in internal/pg; tests supply a fake. Every method is
// context-bounded and the implementation enforces that a deadline is present.
// An error from Dump, VerifyTOC or Probe's psql check matches the context's
// error when the context's end stopped the tool, and
// scheduler.ErrGroupSurvived when the tool's process group outlived its
// SIGKILL, whatever the tool's exit or the context.
type PGTool interface {
	// Probe performs a TCP dial followed by an authenticated round-trip to
	// classify connect/auth/version failures and report the server major version.
	Probe(ctx context.Context, c Conn) (serverMajor int, kind FailKind, err error)

	// Dump streams a network custom-format pg_dump for c to w and returns the
	// process exit code and, for a failure, a description that holds no stderr
	// byte. A pg_dump the image cannot run is an error with exit code 0, so it
	// never reads as a pg_dump failure. pg_dump runs as a local child process,
	// so ctx cancellation terminates it directly.
	Dump(ctx context.Context, c Conn, w io.Writer) (exitCode int, diagnosis string, err error)

	// VerifyTOC runs a local `pg_restore --list` against the custom-format
	// archive in the open file f, read from its start. It needs no network
	// and no daemon. Returns nil iff the list succeeds and so does its
	// subprocess cleanup. Its error matches ErrUnreadableArchive only when
	// pg_restore refused to read the archive's header or table of contents; no
	// failure's text names a path.
	VerifyTOC(ctx context.Context, f *os.File) error
}

// ErrUnreadableArchive is what a VerifyTOC error matches when pg_restore
// refused to read the archive's header or table of contents (its own exit 1):
// the one check failure that makes a dump truncated.
var ErrUnreadableArchive = errors.New("pg_restore --list failed (TOC unreadable)")

// Reason is the closed dump-result taxonomy.
type Reason string

// ReasonOK and the following constants are the valid Reason values for a dump result.
const (
	ReasonOK              Reason = "ok"
	reasonEmpty           Reason = "empty"
	reasonTruncated       Reason = "truncated"
	reasonTimeout         Reason = "timeout"
	reasonKilled          Reason = "killed"
	ReasonPGError         Reason = "pg_error"
	reasonConnectError    Reason = "connect_error"
	reasonAuthError       Reason = "auth_error"
	reasonVersionMismatch Reason = "version_mismatch"
	reasonOther           Reason = "other"
	ReasonDuplicate       Reason = "duplicate"
	ReasonInvalid         Reason = "invalid"
	reasonMkdirFailed     Reason = "mkdir_failed"
	reasonRenameFailed    Reason = "rename_failed"
	reasonSkipped         Reason = "skipped"
)

// Reasons returns every Reason value.
func Reasons() []Reason {
	return []Reason{
		ReasonOK, reasonEmpty, reasonTruncated, reasonTimeout, reasonKilled, ReasonPGError,
		reasonConnectError, reasonAuthError, reasonVersionMismatch, reasonOther, ReasonDuplicate,
		ReasonInvalid, reasonMkdirFailed, reasonRenameFailed, reasonSkipped,
	}
}

// Result is one database's outcome from a dump run.
type Result struct {
	// cause is a failure's own error for the log line alone; its text can
	// name a path, so it never reaches Detail. finish clears it.
	cause         error
	Host          string
	DBName        string
	Reason        Reason
	Detail        string // operator line for the log and an ok run answer, e.g. "ok (4823104 bytes)"
	Bytes         int64
	ServerVersion int // server major version from the probe (server_version_num/10000), 0 if unknown
	Port          int
	Duration      time.Duration
	// owner is the uid an ok result's dump file belongs to, which retention
	// counts by (pruneOldDumps).
	owner uint32
}

// OK reports whether the dump succeeded.
func (r *Result) OK() bool { return r.Reason == ReasonOK }

// CycleOK reports whether a cycle fully succeeded: at least one database was
// configured and every one dumped and verified. It is the one verdict behind
// the health verdict, the last-run record, the POST /api/dumps/run answer and
// the `run` exit code. A cycle over zero databases dumped nothing and is not a
// success.
func CycleOK(results []Result) bool {
	if len(results) == 0 {
		return false
	}
	for i := range results {
		if !results[i].OK() {
			return false
		}
	}
	return true
}

// survivedResult is the Result for a tool whose process group outlived its
// SIGKILL. It wins over the context and the tool's exit, because timeout,
// killed or pg_error would hide the leftover processes from the operator.
func survivedResult(tool string, err error) Result {
	return Result{Reason: reasonOther, Detail: tool + " left a process that outlived SIGKILL", cause: err}
}

// classify maps a pg_dump exit code, a context error, and a typed FailKind
// from the boundary to a Reason. A cancelled/timed-out context wins over any
// exit code, and a boundary-classified failure wins over a generic non-zero
// exit. No stderr substring matching is ever used.
func classify(exitCode int, ctxErr error, kind FailKind) Reason {
	switch {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		return reasonTimeout
	case errors.Is(ctxErr, context.Canceled):
		return reasonKilled
	}
	switch kind {
	case FailConnect:
		return reasonConnectError
	case FailAuth:
		return reasonAuthError
	case FailVersion:
		return reasonVersionMismatch
	case FailNone:
		// fall through to exit-code handling
	}
	if exitCode != 0 {
		return ReasonPGError
	}
	return reasonOther
}

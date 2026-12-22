package dump

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/cplieger/go/scheduler/v3"
)

// Conn is the network coordinates of one database. It carries no password:
// libpq resolves credentials from .pgpass keyed on host:port:dbname:user.
type Conn struct {
	Host   string
	DBName string
	User   string
	Port   int
}

// FailKind is a typed classification the pg boundary returns from Probe so
// the orchestrator can map a probe failure to a Reason structurally, never by
// substring-matching stderr.
type FailKind int

const (
	// FailNone means no boundary-classified failure occurred.
	FailNone FailKind = iota
	// FailConnect means the host was unreachable or refused the connection.
	FailConnect
	// FailAuth means the role, its password, its password file, its
	// pg_hba.conf entry or a privilege was refused, or the database is missing.
	FailAuth
	// FailVersion means the client pg_dump major is older than the server major.
	FailVersion
	// FailOther means psql failed the check for any other reason, such as a
	// TLS setup failure or a server with no free connection slot.
	FailOther
)

// PGTool is the external boundary the orchestrator depends on, implemented
// in internal/pg; tests supply a fake. Every method refuses a context with no
// deadline. A tool that did not exit on its own (it could not start, or a
// signal or the context's end stopped it) is an error, and so is a process
// group that outlived its SIGKILL, matching scheduler.ErrGroupSurvived
// whatever the tool's exit. Whether a stop ended an unclassified failure is
// settle's call, from the attempt's own context, never from the error.
type PGTool interface {
	// Probe performs a TCP dial followed by an authenticated round-trip to
	// classify a failed check by its FailKind and report the server major
	// version. An error with FailNone is unclassified; FailOther comes with
	// an error whose text holds no stderr byte.
	Probe(ctx context.Context, c Conn) (serverMajor int, kind FailKind, err error)

	// Dump streams a network custom-format pg_dump for c to w and returns
	// either pg_dump's own non-zero exit code with a description that holds no
	// stderr byte, or an error with exit code 0. A pg_dump the image cannot run
	// is such an error, so it never reads as a pg_dump failure.
	Dump(ctx context.Context, c Conn, w io.Writer) (exitCode int, diagnosis string, err error)

	// VerifyTOC runs a local `pg_restore --list` against the custom-format
	// archive in the open file f, read from its start. It needs no network
	// and no daemon. Returns nil iff the list succeeds and so does its
	// subprocess cleanup. Its error matches ErrUnreadableArchive only when
	// pg_restore exited 1 on its own, refusing to read the archive's header or
	// table of contents; no failure's text names the archive's path.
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
	// stands marks a failure whose evidence is its own (a tool's verdict, a
	// refusal at the dump's name, a failed final rename, a group that outlived
	// SIGKILL), so a stop that ended the attempt never replaces it (settle).
	stands bool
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
// SIGKILL. It stands over the context and the tool's exit, because timeout,
// killed or pg_error would hide the leftover processes from the operator.
func survivedResult(tool string, err error) Result {
	return Result{Reason: reasonOther, Detail: tool + " left a process that outlived SIGKILL", cause: err, stands: true}
}

// probeResult is the Result of a probe that failed, and false for one that
// passed. A group that outlived SIGKILL and a kind the boundary classified
// stand: FailOther with its error's text as the detail, the other kinds with
// that error as their cause. An unclassified error is other, with its text
// as the detail.
func probeResult(kind FailKind, err error) (Result, bool) {
	var reason Reason
	switch {
	case errors.Is(err, scheduler.ErrGroupSurvived):
		return survivedResult("psql", err), true
	case kind == FailConnect:
		reason = reasonConnectError
	case kind == FailAuth:
		reason = reasonAuthError
	case kind == FailVersion:
		reason = reasonVersionMismatch
	case kind == FailOther:
		return Result{Reason: reasonOther, Detail: err.Error(), stands: true}, true
	case err != nil:
		return Result{Reason: reasonOther, Detail: err.Error()}, true
	default:
		return Result{}, false
	}
	return Result{Reason: reason, Detail: string(reason), cause: err, stands: true}, true
}

// settle is an attempt's one stop decision, taken with ctxErr, the attempt's
// context error sampled once when the attempt returned and before its
// cleanup. Once that context has ended, a failure that does not stand reads
// killed, or timeout when the attempt's own deadline passed, and keeps no
// other detail and no cause, so no coincident diagnostic reaches the log.
// Success, a standing failure and any failure under a live context are r as
// it is: a context error a stage's own error wraps is then that stage's
// diagnostic.
func settle(ctxErr error, r *Result) Result {
	if ctxErr == nil || r.OK() || r.stands {
		return *r
	}
	reason := reasonKilled
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		reason = reasonTimeout
	}
	return Result{Reason: reason, Detail: string(reason)}
}

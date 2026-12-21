// Package pg is the external boundary over the pg_dump / pg_restore / psql
// command-line tools. It implements dump.PGTool. Every invocation builds an
// explicit []string argv (never a shell string) under a context whose
// deadline is enforced here.
//
// argv construction and exit-code handling follow patterns from
// orgrim/pg_back (BSD-2-Clause; see THIRD_PARTY_NOTICES.md). The connect-vs-auth probe
// (dial-then-psql) is original to this project.
package pg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/dump"
)

// errNoDeadline is returned by every boundary method when handed a context
// without a deadline.
var errNoDeadline = errors.New("pg: context has no deadline")

// stderrCap bounds captured pg_dump/psql stderr so a chatty tool cannot flood
// the logs.
const stderrCap = 2048

// exitCannotExecute and exitCommandNotFound are the shell and dynamic-loader
// convention for "the file is there and cannot be run": musl's loader exits 127
// on an unresolved symbol, which is what a pg client whose libpq is missing
// does. psql uses neither code for an authentication failure, which is what
// makes them safe to read as an image fault.
const (
	exitCannotExecute   = 126
	exitCommandNotFound = 127
)

// newCommand builds every child process this package spawns (pg_dump,
// pg_restore, psql), each in its own process group that the scheduler library
// stops as a whole.
var newCommand = scheduler.NewCommandRunner(scheduler.DefaultGrace)

// Tool runs the PostgreSQL client binaries as a network client. Credentials
// flow only through the child environment (PGPASSFILE), never argv.
type Tool struct {
	dumpBin     string
	restoreBin  string
	psqlBin     string
	pgPassFile  string
	dialTimeout time.Duration

	clientOnce  sync.Once
	clientMajor int // resolved lazily from `pg_dump --version`; 0 if unknown
}

// requiredBins are the PostgreSQL client binaries the image must ship and the
// health preflight verifies; New() and BinariesRunnable share this single list
// so the two can never drift.
var requiredBins = []string{"pg_dump", "pg_restore", "psql"}

// New builds a Tool. pgPassFile is exported into each child as PGPASSFILE.
func New(pgPassFile string) *Tool {
	return &Tool{
		dumpBin:     requiredBins[0],
		restoreBin:  requiredBins[1],
		psqlBin:     requiredBins[2],
		pgPassFile:  pgPassFile,
		dialTimeout: 5 * time.Second,
	}
}

var _ dump.PGTool = (*Tool)(nil)

// BinariesRunnable reports whether pg_dump, pg_restore, and psql resolve on
// PATH and actually execute, by running each one's --version. The health
// preflight calls it; any failure is an image/build error. Requires a context
// with a deadline, like every other method here.
//
// Resolving the binaries with exec.LookPath is not enough: it proves the
// execute bit and says nothing about whether the binary links. An apk revision
// or base-digest bump that leaves the clients in place without their libpq
// keeps every LookPath green while musl's loader exits the process 127 with
// "symbol not found", so the container would report healthy and fail every
// dump.
func BinariesRunnable(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		return errNoDeadline
	}
	for _, bin := range requiredBins {
		cmd := newCommand(ctx, bin, "--version")
		cmd.Stdout = io.Discard
		var errBuf boundedBuffer
		errBuf.max = stderrCap
		cmd.Stderr = &errBuf
		code, err := run(cmd)
		if err != nil {
			return fmt.Errorf("required client binary %s failed: %w", bin, err)
		}
		if code != 0 {
			return errors.New("required client binary " + bin + " does not run: " + diagnoseLocal(bin+" --version", code, errBuf.String()))
		}
	}
	return nil
}

// Dump streams a network custom-format pg_dump for c into w. pg_dump is a
// local child process, so ctx cancellation reaches it directly. Returns the
// process exit code and, for a non-zero exit, diagnose's reading of stderr.
func (t *Tool) Dump(ctx context.Context, c dump.Conn, w io.Writer) (exitCode int, diagnosis string, err error) {
	if _, ok := ctx.Deadline(); !ok {
		return 0, "", errNoDeadline
	}
	args := []string{
		"--format=custom",
		"--host=" + c.Host,
		"--port=" + strconv.Itoa(c.Port),
		"--username=" + c.User,
		"--no-password",
		"--dbname=" + c.DBName,
	}
	cmd := newCommand(ctx, t.dumpBin, args...)
	cmd.Stdout = w
	var errBuf boundedBuffer
	errBuf.max = stderrCap
	cmd.Stderr = &errBuf
	cmd.Env = t.childEnv()

	code, runErr := run(cmd)
	if code == 0 {
		return 0, "", runErr
	}
	return code, diagnose("pg_dump", code, errBuf.String()), runErr
}

// VerifyTOC runs a local `pg_restore --list` against the custom-format
// archive in f, given to it on standard input from the file's start, so it
// reads the open file the caller commits and never a path: no network, no
// daemon. It checks that the archive header and its table of contents read
// back, not a full restore; stageAndReplace runs it only after pg_dump exited
// 0 and before it publishes the file. Returns nil iff the list succeeds and
// its process group ends. No failure's text names a path: it is
// errNoDeadline, the rewind's reason, run's error (scheduler's start error
// carries the errno alone) or diagnoseLocal's reading of stderr.
func (t *Tool) VerifyTOC(ctx context.Context, f *os.File) error {
	if _, ok := ctx.Deadline(); !ok {
		return errNoDeadline
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("cannot rewind the staged archive: %w", filesafe.ReduceOSError(err))
	}
	cmd := newCommand(ctx, t.restoreBin, "--list")
	cmd.Stdin = f
	cmd.Stdout = io.Discard
	var errBuf boundedBuffer
	errBuf.max = stderrCap
	cmd.Stderr = &errBuf
	code, err := run(cmd)
	if err != nil {
		return err
	}
	if code != 0 {
		return errors.New(diagnoseLocal("pg_restore --list", code, errBuf.String()))
	}
	return nil
}

// Probe classifies one database before a dump is attempted, separating
// connect from auth without matching stderr: a failed TCP dial is
// connect_error; a dial success with a failed psql round-trip is auth_error.
// On success it reports version_mismatch when the shipped client major is
// older than the server.
func (t *Tool) Probe(ctx context.Context, c dump.Conn) (int, dump.FailKind, error) {
	if _, ok := ctx.Deadline(); !ok {
		return 0, dump.FailNone, errNoDeadline
	}

	dialCtx := ctx
	if t.dialTimeout > 0 {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, t.dialTimeout)
		defer cancel()
	}
	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, dump.FailNone, ctxErr
		}
		return 0, dump.FailConnect, err
	}
	_ = conn.Close()

	cmd := newCommand(ctx, t.psqlBin,
		"--no-password", "-tAX", "-q",
		"-h", c.Host, "-p", strconv.Itoa(c.Port), "-U", c.User, "-d", c.DBName,
		"-c", "SELECT current_setting('server_version_num')")
	cmd.Env = t.childEnv()
	var outBuf, errBuf boundedBuffer
	outBuf.max = 64
	errBuf.max = stderrCap
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	code, rerr := run(cmd)
	if rerr != nil || code != 0 {
		kind, perr := probeFailure(code, rerr, errBuf.String())
		return 0, kind, perr
	}

	serverNum, _ := strconv.Atoi(strings.TrimSpace(outBuf.String()))
	serverMajor := serverNum / 10000 // correct for PostgreSQL 10+ (all modern servers)
	if cm := t.clientMajorCached(ctx); cm > 0 && serverMajor > cm {
		return serverMajor, dump.FailVersion,
			errors.New("client major " + strconv.Itoa(cm) + " older than server major " +
				strconv.Itoa(serverMajor) + " (bump the pg-autodump image)")
	}
	return serverMajor, dump.FailNone, nil
}

// probeFailure classifies a psql probe that did not exit cleanly. The TCP dial
// has already succeeded, so the host is up and what remains is telling an
// environment fault from a real authentication or missing-database failure.
// stderr is the bounded psql stderr, read only through diagnose.
func probeFailure(code int, rerr error, stderr string) (dump.FailKind, error) {
	// A psql that did not exit on its own (a start failure, a context end, a
	// group that outlived its SIGKILL) is never auth: the orchestrator
	// classifies its error.
	if rerr != nil {
		return dump.FailNone, rerr
	}
	detail := diagnose("psql probe", code, stderr)
	// The loader's own verdict: the file was there and could not be run. Also
	// an environment fault, and it must never read as auth — an operator sent
	// to the dbdumper_ro password by reason=auth_error never looks at the
	// image, which is where the fault is.
	if code == exitCannotExecute || code == exitCommandNotFound {
		return dump.FailNone, errors.New(detail)
	}
	// A non-zero psql exit on a reachable host is auth or a missing database,
	// not reachability.
	return dump.FailAuth, errors.New(detail)
}

// diagnostic maps a libpq, server or loader message to a fixed description.
// A line matches when it holds every string of one of match's entries.
type diagnostic struct {
	text  string
	match [][]string
}

// loaderFailure reads a client the loader could not start: the one reading
// that applies to a tool that connects to no server (diagnoseLocal).
var loaderFailure = diagnostic{"a client library failed to load (symbol not found), so the image is broken", [][]string{{"symbol not found"}, {"Error relocating"}}}

// diagnostics is ordered most specific first. libpq 14+ prints every server
// FATAL on a "connection to server ... failed:" line, so the connect entry
// matches only libpq's own connect failures and an unlisted FATAL falls to
// the exit status.
var diagnostics = []diagnostic{
	loaderFailure,
	{"the server refused the password from the password file (check the role's line in PGPASSFILE)", [][]string{{"retrieved from file"}}},
	{"libpq could not use the password file (check PGPASSFILE's path, owner and mode 0600)", [][]string{{"password file"}}},
	{"password authentication failed (check the role's password in PGPASSWORD or PGPASSFILE)", [][]string{{"password authentication failed"}}},
	{"the server asked for a password and neither PGPASSWORD nor PGPASSFILE has one for this host, port, database and role", [][]string{{"no password supplied"}}},
	{"the server's pg_hba.conf has no entry for this client", [][]string{{"no pg_hba.conf entry"}, {"pg_hba.conf rejects"}}},
	{"the database does not exist", [][]string{{"database \"", "does not exist"}}},
	{"the role does not exist", [][]string{{"role \"", "does not exist"}}},
	{"the server refused an option from PGOPTIONS", [][]string{{"invalid value for parameter"}, {"unrecognized configuration parameter"}, {"invalid command-line argument"}, {"permission denied to set parameter"}, {"cannot be changed"}, {"cannot be set after connection start"}}},
	{"permission denied (the role lacks a privilege the dump needs)", [][]string{{"permission denied"}}},
	{"server version mismatch (the client is older than the server, so bump the pg-autodump image)", [][]string{{"server version mismatch"}}},
	{"the server cancelled a query at statement_timeout", [][]string{{"statement timeout"}}},
	{"the server has no free connection slot", [][]string{{"too many connections"}, {"too many clients"}, {"connection slots are reserved"}}},
	{"the server is starting up, shutting down or in recovery", [][]string{{"the database system is"}}},
	{"the TLS connection setup failed (check the PGSSL settings and their files)", [][]string{{"SSL error"}, {"SSL SYSCALL error"}, {"SSL connection has been closed"}, {"server does not support SSL"}, {"certificate verify failed"}, {"could not open certificate file"}, {"could not read certificate file"}, {"root certificate file"}, {"could not open private key file"}, {"could not load private key file"}, {"private key file"}}},
	{"the server closed the connection", [][]string{{"server closed the connection"}}},
	{"out of memory", [][]string{{"out of memory"}}},
	{"could not resolve the host name", [][]string{{"could not translate host name"}}},
	{"could not connect to the server", [][]string{{"could not connect"}, {"Connection refused"}, {"timeout expired"}, {"No route to host"}, {"Network is unreachable"}}},
}

// diagnose returns "<tool>: <description>" for the first diagnostics entry
// stderr matches, else "<tool> exited <code>". No stderr byte reaches the
// result: libpq and the server quote the PGPASSFILE path, PGOPTIONS values
// and TLS file paths, and the result reaches the log.
func diagnose(tool string, code int, stderr string) string {
	return diagnoseWith(diagnostics, tool, code, stderr)
}

// diagnoseLocal is diagnose for a tool that connects to no server (a --version
// or --list run): only loaderFailure applies, since a libpq or server reading
// would send the operator to a database role or a connection.
func diagnoseLocal(tool string, code int, stderr string) string {
	return diagnoseWith([]diagnostic{loaderFailure}, tool, code, stderr)
}

func diagnoseWith(table []diagnostic, tool string, code int, stderr string) string {
	lines := strings.Split(stderr, "\n")
	for _, d := range table {
		for _, line := range lines {
			if matchesAny(line, d.match) {
				return tool + ": " + d.text
			}
		}
	}
	return tool + " exited " + strconv.Itoa(code)
}

func matchesAny(line string, match [][]string) bool {
	for _, subs := range match {
		if containsAll(line, subs) {
			return true
		}
	}
	return false
}

func containsAll(line string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(line, sub) {
			return false
		}
	}
	return true
}

// childEnv builds the child environment: parent env plus PGPASSFILE. exec
// keeps the last entry of a repeated key, so an inherited PGPASSFILE loses.
// No secret is ever placed here or on the command line.
func (t *Tool) childEnv() []string {
	return append(os.Environ(), "PGPASSFILE="+t.pgPassFile)
}

// clientMajorCached resolves the shipped pg_dump major version once, caching
// the result. Any failure caches 0 so the version comparison is skipped
// (never a false version_mismatch).
func (t *Tool) clientMajorCached(ctx context.Context) int {
	t.clientOnce.Do(func() {
		cmd := newCommand(ctx, t.dumpBin, "--version")
		var out bytes.Buffer
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil {
			return
		}
		t.clientMajor = parseMajor(out.String())
	})
	return t.clientMajor
}

// parseMajor extracts the major version from a `pg_dump (PostgreSQL) 18.1`
// version line: the first whitespace-separated token whose leading digits form
// an integer. Returns 0 when no version token is found.
func parseMajor(versionLine string) int {
	for tok := range strings.FieldsSeq(versionLine) {
		end := 0
		for end < len(tok) && tok[end] >= '0' && tok[end] <= '9' {
			end++
		}
		if end > 0 {
			n, err := strconv.Atoi(tok[:end])
			if err == nil {
				return n
			}
		}
	}
	return 0
}

// run executes cmd and returns its exit code with a nil error when the tool
// exited on its own (-1 for a signal the context did not send). Any other end
// is code 0 with Wait's error, which matches the context's error when the
// context's stop reached the tool and scheduler.ErrGroupSurvived when the
// group outlived its SIGKILL, whatever the exit.
func run(cmd *scheduler.Command) (int, error) {
	err := cmd.Run()
	ee, exited := errors.AsType[*exec.ExitError](err)
	if !exited || errors.Is(err, scheduler.ErrGroupSurvived) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return 0, err
	}
	return ee.ExitCode(), nil
}

// boundedBuffer captures at most max bytes while always reporting full writes,
// so a child process is never blocked by a full stderr pipe.
type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) <= rem {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }

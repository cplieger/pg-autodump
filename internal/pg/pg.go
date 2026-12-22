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

// exitCannotExecute and exitCommandNotFound are POSIX's statuses for a command
// found but not executable (126) and one not found (127) (XCU 2.8.2); musl's
// loader also exits 127 when it cannot resolve a library or symbol
// (ldso/dynlink.c), as for a client whose libpq is missing. The PostgreSQL
// clients use neither for a failure of their own (psql exits 1 to 3, pg_dump
// and pg_restore 1), so both are image faults.
const (
	exitCannotExecute   = 126
	exitCommandNotFound = 127
)

func imageFault(code int) bool {
	return code == exitCannotExecute || code == exitCommandNotFound
}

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

// BinariesRunnable reports whether pg_dump, pg_restore and psql resolve on
// PATH and run, by running each one's --version under ctx, which must carry a
// deadline; a failure names the client. exec.LookPath alone cannot tell: a
// client whose libpq is gone keeps its execute bit while musl's loader exits
// it 127, so the health preflight would pass and every dump fail.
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
		code, err := run(bin+" --version", cmd)
		if err != nil {
			return fmt.Errorf("required client binary failed: %w", err)
		}
		if code != 0 {
			return errors.New("required client binary " + bin + " does not run: " + diagnoseLocal(bin+" --version", code, errBuf.String()))
		}
	}
	return nil
}

// Dump streams a network custom-format pg_dump for c into w. pg_dump is a
// local child process, so ctx cancellation reaches it directly. Returns the
// process exit code and, for a non-zero exit, diagnose's reading of stderr;
// an imageFault exit is an error with code 0 and diagnoseLocal's reading.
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

	code, runErr := run("pg_dump", cmd)
	switch {
	case code == 0:
		return 0, "", runErr
	case imageFault(code):
		return 0, "", errors.New(diagnoseLocal("pg_dump", code, errBuf.String()))
	}
	return code, diagnose("pg_dump", code, errBuf.String()), runErr
}

// VerifyTOC feeds `pg_restore --list` the open file f from its start, so it
// never reads a path. Only an exit 1 that run reports as pg_restore's own
// status (pg_fatal) is the archive's refusal, dump.ErrUnreadableArchive with
// the exit status alone; any other non-zero exit is diagnoseLocal's reading,
// and a pg_restore that did not exit on its own is run's error.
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
	code, err := run("pg_restore --list", cmd)
	switch {
	case err != nil:
		return err
	case code == 0:
		return nil
	case code == 1:
		return fmt.Errorf("%w: pg_restore --list exited 1", dump.ErrUnreadableArchive)
	}
	return errors.New(diagnoseLocal("pg_restore --list", code, errBuf.String()))
}

// Probe classifies one database before a dump is attempted, separating
// connect from auth without matching stderr. The TCP dial has its own budget,
// dialTimeout, inside ctx's: a dial that fails, its own budget's end
// included, is FailConnect while ctx is live, and ctx's error with FailNone
// once ctx has ended. After a dial that works, a psql that exits non-zero on
// its own is FailAuth, except an image fault (exit 126 or 127), which, like a
// psql that did not exit on its own, is a FailNone error (probeFailure). On
// success it reports FailVersion when the shipped client major is older than
// the server.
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
	code, rerr := run("psql probe", cmd)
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
// stderr is the bounded psql stderr, read only through diagnose or
// diagnoseLocal.
func probeFailure(code int, rerr error, stderr string) (dump.FailKind, error) {
	// A psql that did not exit on its own (a start failure, a context end, a
	// group that outlived its SIGKILL) is never auth: the orchestrator
	// classifies its error.
	if rerr != nil {
		return dump.FailNone, rerr
	}
	// An imageFault is an environment fault and must never read as auth: an
	// operator sent to the dbdumper_ro password by reason=auth_error never
	// looks at the image, which is where the fault is.
	if imageFault(code) {
		return dump.FailNone, errors.New(diagnoseLocal("psql probe", code, stderr))
	}
	// A non-zero psql exit on a reachable host is auth or a missing database,
	// not reachability.
	return dump.FailAuth, errors.New(diagnose("psql probe", code, stderr))
}

// diagnostic maps a libpq, server or loader message to a fixed description.
// A line matches when it holds every string of one of match's entries.
type diagnostic struct {
	text  string
	match [][]string
}

// loaderFailure matches the loader's unresolved-symbol and relocation lines,
// the one reading diagnoseLocal applies.
var loaderFailure = diagnostic{"a client library failed to load (symbol not found), so the image is broken", [][]string{{"symbol not found"}, {"Error relocating"}}}

// diagnostics is ordered most specific first. libpq 14+ prints every server
// FATAL on a "connection to server ... failed:" line, so the connect entry
// matches only libpq's own connect failures and an unlisted FATAL falls to
// the exit status.
var diagnostics = []diagnostic{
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

// diagnoseLocal is diagnose for a run no server took part in (a --version
// run, an imageFault exit): it recognises loaderFailure and otherwise reports
// the exit status, so no libpq or server reading sends the operator to a
// database role or a connection.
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

// run executes cmd and returns the exit code the runner reports, with a nil
// error, for a tool that exited with a status of its own. Any other end is
// code 0 with an error that starts with tool, a fixed name: the runner's
// error, for a start failure, for a stop whose SIGTERM reached a live group
// (it wraps the context's error, whatever the status the tool then exited
// with) and for a group that outlived its SIGKILL (it matches
// scheduler.ErrGroupSurvived, whatever the exit); or errSignalled for any
// other signal, which can still be the stop's when its SIGTERM found the
// group gone. Whether a stop ended the tool is the caller's call, from its
// own context.
func run(tool string, cmd *scheduler.Command) (int, error) {
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	ee, exited := errors.AsType[*exec.ExitError](err)
	if !exited || errors.Is(err, scheduler.ErrGroupSurvived) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return 0, fmt.Errorf("%s: %w", tool, err)
	}
	if ee.ExitCode() == -1 {
		return 0, fmt.Errorf("%s: %w (%s)", tool, errSignalled, ee.ProcessState)
	}
	return ee.ExitCode(), nil
}

// errSignalled is run's error for a tool that a signal ended, such as the
// kernel's out-of-memory killer, so that no caller reads it as the tool's own
// failure.
var errSignalled = errors.New("ended by a signal")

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

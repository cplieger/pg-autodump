package pg

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/spec"
)

func probeTestCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// fakePsqlBin writes an executable stand-in for psql that ignores its args and
// runs body, so Probe can be exercised without a real PostgreSQL server.
func fakePsqlBin(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fakepsql")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeClientPATH stages a stand-in for every required client binary in one
// directory and puts that directory on PATH, so BinariesRunnable resolves the
// fakes. bodies maps a binary name to its script; any name it omits gets one
// that succeeds.
func fakeClientPATH(t *testing.T, bodies map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for _, bin := range requiredBins {
		body, ok := bodies[bin]
		if !ok {
			body = "#!/bin/sh\nprintf 'fake (PostgreSQL) 18.6\\n'\n"
		}
		if err := os.WriteFile(filepath.Join(dir, bin), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

// Probe dials the host first: a refused dial is FailConnect, while a dial that
// works followed by a psql whose password the server refused is FailAuth.
func TestProbeClassifiesConnectVsAuth(t *testing.T) {
	t.Run("dial ok and a refused password is auth", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		_, portStr, _ := net.SplitHostPort(l.Addr().String())
		port, _ := strconv.Atoi(portStr)

		tool := New("/secrets/.pgpass")
		tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\necho 'FATAL: password authentication failed' >&2\nexit 1\n")

		major, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
		if kind != dump.FailAuth {
			t.Fatalf("Probe kind = %v, want FailAuth (dial succeeded, psql exited non-zero)", kind)
		}
		if perr == nil {
			t.Fatal("Probe err = nil, want a non-nil auth error")
		}
		if major != 0 {
			t.Errorf("Probe serverMajor = %d, want 0 on an auth failure", major)
		}
		want := "psql probe: password authentication failed (check the role's password in PGPASSWORD or PGPASSFILE)"
		if perr.Error() != want {
			t.Errorf("Probe err = %q, want %q", perr.Error(), want)
		}
	})

	t.Run("refused dial is connect", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, portStr, _ := net.SplitHostPort(l.Addr().String())
		port, _ := strconv.Atoi(portStr)
		_ = l.Close()

		tool := New("/secrets/.pgpass")
		tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\nexit 0\n") // must never run on a refused dial
		_, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
		if kind != dump.FailConnect {
			t.Fatalf("Probe kind = %v, want FailConnect (dial refused)", kind)
		}
		if perr == nil {
			t.Fatal("Probe err = nil, want the dial error")
		}
	})
}

// Probe's post-dial psql failure has two more arms beyond the auth case above:
// an unstartable psql (vanished binary, fork failure) is an environment fault,
// so Probe must surface FailNone plus the exec error rather than auth; and a
// non-zero exit with empty stderr is FailOther with a synthetic
// "psql probe exited N" detail.
func TestProbePostDialPsqlFailureArms(t *testing.T) {
	t.Run("exec start failure after dial is not auth", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		_, portStr, _ := net.SplitHostPort(l.Addr().String())
		port, _ := strconv.Atoi(portStr)

		tool := New("/secrets/.pgpass")
		tool.psqlBin = filepath.Join(t.TempDir(), "no-such-psql") // never created
		_, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
		if kind != dump.FailNone {
			t.Fatalf("Probe kind = %v, want FailNone (exec start failure is an environment fault, not auth)", kind)
		}
		if perr == nil {
			t.Fatal("Probe err = nil, want the exec start error surfaced")
		}
	})

	t.Run("non-zero exit with empty stderr uses exit-code fallback", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		_, portStr, _ := net.SplitHostPort(l.Addr().String())
		port, _ := strconv.Atoi(portStr)

		tool := New("/secrets/.pgpass")
		tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\nexit 3\n") // non-zero, writes nothing to stderr
		_, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
		if kind != dump.FailOther {
			t.Fatalf("Probe kind = %v, want FailOther (dial ok, psql exited non-zero with no reading)", kind)
		}
		if perr == nil || perr.Error() != "psql probe exited 3" {
			t.Fatalf("Probe err = %v, want %q (empty-stderr fallback)", perr, "psql probe exited 3")
		}
	})
}

// On a successful probe Probe reads server_version_num and reports
// version_mismatch only when the shipped client major is older than the
// server.
func TestProbeVersionClassification(t *testing.T) {
	t.Run("server newer than client is version_mismatch", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		_, portStr, _ := net.SplitHostPort(l.Addr().String())
		port, _ := strconv.Atoi(portStr)

		tool := New("/secrets/.pgpass")
		tool.dumpBin = fakePsqlBin(t, "#!/bin/sh\necho 'pg_dump (PostgreSQL) 15.2'\n") // client major 15
		tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\necho 170004\n")                      // server major 17

		major, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
		if kind != dump.FailVersion {
			t.Fatalf("Probe kind = %v, want FailVersion (server 17 > client 15)", kind)
		}
		if major != 17 {
			t.Errorf("Probe serverMajor = %d, want 17", major)
		}
		// The version-mismatch arm's error carries the version gap so finish()
		// logs the actionable "client N < server M" for the operator.
		if perr == nil {
			t.Fatal("Probe err = nil, want the version-gap error surfaced for the operator log")
		}
		if !strings.Contains(perr.Error(), "client major 15 older than server major 17") {
			t.Errorf("Probe err = %q, want it to carry the client-older-than-server version gap", perr.Error())
		}
	})

	t.Run("server not newer than client is success", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		_, portStr, _ := net.SplitHostPort(l.Addr().String())
		port, _ := strconv.Atoi(portStr)

		tool := New("/secrets/.pgpass")
		tool.dumpBin = fakePsqlBin(t, "#!/bin/sh\necho 'pg_dump (PostgreSQL) 18.0'\n") // client major 18
		tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\necho 180000\n")                      // server major 18

		major, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
		if kind != dump.FailNone {
			t.Fatalf("Probe kind = %v, want FailNone (server 18 == client 18)", kind)
		}
		if major != 18 {
			t.Errorf("Probe serverMajor = %d, want 18", major)
		}
		if perr != nil {
			t.Errorf("Probe err = %v, want nil on success", perr)
		}
	})
}

// A context timeout while psql is mid-flight classifies as a context error
// (so classify maps it to timeout/killed), never a spurious auth_error.
func TestProbeCtxTimeoutNotAuth(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, portStr, _ := net.SplitHostPort(l.Addr().String())
	port, _ := strconv.Atoi(portStr)

	tool := New("/secrets/.pgpass")
	tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\nexec sleep 10\n") // outlives the deadline; exec so kill closes the pipe
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	_, kind, perr := tool.Probe(ctx, dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
	if kind != dump.FailNone {
		t.Fatalf("Probe kind = %v, want FailNone (a ctx timeout must not classify as auth)", kind)
	}
	if !errors.Is(perr, context.DeadlineExceeded) {
		t.Fatalf("Probe err = %v, want context.DeadlineExceeded", perr)
	}
}

// VerifyTOC's exit decides, and no stderr byte (a path, for one) reaches the
// error.
func TestVerifyTOCExitClassification(t *testing.T) {
	t.Run("a clean run (exit zero) is nil", func(t *testing.T) {
		tool := New("/secrets/.pgpass")
		tool.restoreBin = fakePsqlBin(t, "#!/bin/sh\nexit 0\n")
		if err := tool.VerifyTOC(probeTestCtx(t), archiveFile(t, "PGDMP")); err != nil {
			t.Fatalf("VerifyTOC(readable toc) = %v, want nil", err)
		}
	})

	const refused = "pg_restore --list failed (TOC unreadable): pg_restore --list exited "
	for _, tc := range []struct {
		name, stderr string
		code         int
		want         string
		archive      bool
	}{
		{"a corrupt archive", "pg_restore: error: input file /dumps/h_5432/app.dump does not appear to be a valid archive", 1, refused + "1", true},
		{"a line only a server reading matches", "pg_restore: error: permission denied for schema public", 1, refused + "1", true},
		{"a loader line on an exit of pg_restore's own", "Error relocating /usr/lib/libpq.so.5: PQclear: symbol not found", 1, refused + "1", true},
		{"an exit pg_restore never gives for an archive", "", 4, "pg_restore --list exited 4", false},
		{"a broken loader", "Error relocating /usr/lib/libpq.so.5: PQclear: symbol not found", 127, "pg_restore --list: a client library failed to load (symbol not found), so the image is broken", false},
		{"a server line on an image fault", "pg_restore: error: permission denied for schema public", 127, "pg_restore --list exited 127", false},
		{"a client that cannot execute", "", 126, "pg_restore --list exited 126", false},
	} {
		t.Run("exit "+strconv.Itoa(tc.code)+", "+tc.name, func(t *testing.T) {
			tool := New("/secrets/.pgpass")
			tool.restoreBin = fakePsqlBin(t, "#!/bin/sh\necho '"+tc.stderr+"' >&2\nexit "+strconv.Itoa(tc.code)+"\n")

			err := tool.VerifyTOC(probeTestCtx(t), archiveFile(t, "PGDMP"))
			if err == nil || err.Error() != tc.want {
				t.Errorf("VerifyTOC err = %v, want %q, so the dump is discarded and no stderr byte is kept", err, tc.want)
			}
			if got := errors.Is(err, dump.ErrUnreadableArchive); got != tc.archive {
				t.Errorf("errors.Is(err, dump.ErrUnreadableArchive) = %v, want %v", got, tc.archive)
			}
		})
	}
}

// VerifyTOC's run-error arm: when pg_restore cannot be started (vanished
// binary / fork failure) run() returns a non-ExitError, distinct from the
// non-zero-exit classification the exit-code arms exercise. Its text names no
// path: scheduler's start error carries the errno alone.
func TestVerifyTOCRunErrorMissingBinary(t *testing.T) {
	tool := New("/secrets/.pgpass")
	tool.restoreBin = filepath.Join(t.TempDir(), "no-such-pg_restore") // never created

	err := tool.VerifyTOC(probeTestCtx(t), archiveFile(t, "PGDMP"))
	if err == nil {
		t.Fatal("VerifyTOC(missing restore binary) = nil, want the start failure surfaced")
	}
	if strings.Contains(err.Error(), filepath.Dir(tool.restoreBin)) || !strings.HasPrefix(err.Error(), "pg_restore --list: ") {
		t.Errorf("VerifyTOC(missing restore binary) = %q, want the tool's name and no path", err)
	}
	if errors.Is(err, dump.ErrUnreadableArchive) {
		t.Errorf("VerifyTOC(missing restore binary) = %q matches ErrUnreadableArchive; no archive was read", err)
	}
}

// A pg client that is present but cannot execute must never be classified as an
// auth failure. With the TCP dial already successful, the loader exits psql 127
// ("symbol not found") when its libpq is missing, and reason=auth_error would
// send whoever reads the dump-failure alert to the dbdumper_ro password instead
// of to the image, which is where the fault is.
func TestProbeNonExecutableClientIsNotAuth(t *testing.T) {
	for _, code := range []int{126, 127} {
		t.Run("psql exits "+strconv.Itoa(code), func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = l.Close() }()
			_, portStr, _ := net.SplitHostPort(l.Addr().String())
			port, _ := strconv.Atoi(portStr)

			tool := New("/secrets/.pgpass")
			tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\n"+
				"echo 'Error relocating /usr/bin/psql: PQconnectdbParams: symbol not found' >&2\n"+
				"exit "+strconv.Itoa(code)+"\n")

			_, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
			if kind == dump.FailAuth {
				t.Fatalf("Probe kind = FailAuth for a psql that exited %d; a client the image cannot "+
					"execute must not be reported as an authentication problem", code)
			}
			if kind != dump.FailNone {
				t.Fatalf("Probe kind = %v, want FailNone (an environment fault, like the unstartable-psql arm)", kind)
			}
			if perr == nil || !strings.Contains(perr.Error(), "symbol not found") {
				t.Fatalf("Probe err = %v, want the loader's relocation error surfaced for the operator log", perr)
			}
		})
	}

	t.Run("an image fault reads only the loader", func(t *testing.T) {
		tool := New("/secrets/.pgpass")
		tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\necho 'psql: error: permission denied for schema public' >&2\nexit 127\n")
		_, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: localPort(t), DBName: "db", User: "u"})
		if kind != dump.FailNone || perr == nil || perr.Error() != "psql probe exited 127" {
			t.Fatalf("Probe = (%v, %v), want (FailNone, %q): no server reading applies to a psql that never ran", kind, perr, "psql probe exited 127")
		}
	})
}

// The health preflight must prove the client binaries RUN, not merely that they
// resolve: a client whose libpq is missing keeps its execute bit and exits 127
// with a relocation error, which exec.LookPath cannot see.
func TestBinariesRunnable(t *testing.T) {
	brokenLibpq := "#!/bin/sh\n" +
		"echo 'Error relocating /usr/bin/pg_dump: PQclear: symbol not found' >&2\nexit 127\n"

	t.Run("clients that run return nil", func(t *testing.T) {
		fakeClientPATH(t, nil)
		if err := BinariesRunnable(probeTestCtx(t)); err != nil {
			t.Fatalf("BinariesRunnable() = %v, want nil when every client runs", err)
		}
	})

	t.Run("a present client that cannot execute is rejected", func(t *testing.T) {
		fakeClientPATH(t, map[string]string{"pg_dump": brokenLibpq})
		// The premise of the whole case: the broken client still resolves, so a
		// LookPath check passes and only running it can tell.
		if _, err := exec.LookPath("pg_dump"); err != nil {
			t.Fatalf("setup: pg_dump does not resolve on PATH (%v), so this case would pass for the wrong reason", err)
		}
		err := BinariesRunnable(probeTestCtx(t))
		if err == nil {
			t.Fatal("BinariesRunnable() = nil for a client that exits 127; an image that cannot dump would report healthy")
		}
		if !strings.Contains(err.Error(), "pg_dump") {
			t.Errorf("BinariesRunnable() error = %q, want it to name the client that failed", err)
		}
		if !strings.Contains(err.Error(), "a client library failed to load (symbol not found)") {
			t.Errorf("BinariesRunnable() error = %q, want the loader diagnosis", err)
		}
		if strings.Contains(err.Error(), "/usr/bin") {
			t.Errorf("BinariesRunnable() error = %q, want no path from the loader's stderr", err)
		}
	})

	t.Run("a --version failure reads only the loader", func(t *testing.T) {
		fakeClientPATH(t, map[string]string{"pg_dump": "#!/bin/sh\necho 'pg_dump: error: permission denied for schema public' >&2\nexit 1\n"})
		err := BinariesRunnable(probeTestCtx(t))
		if want := "required client binary pg_dump does not run: pg_dump --version exited 1"; err == nil || err.Error() != want {
			t.Errorf("BinariesRunnable() = %v, want %q", err, want)
		}
	})

	t.Run("a client that cannot start names no path", func(t *testing.T) {
		fakeClientPATH(t, map[string]string{"pg_dump": "#!/nonexistent/interpreter\n"})
		err := BinariesRunnable(probeTestCtx(t))
		if err == nil || !strings.HasPrefix(err.Error(), "required client binary failed: pg_dump --version: ") || strings.Contains(err.Error(), "/") {
			t.Errorf("BinariesRunnable() = %v, want an error naming the client's run and no path", err)
		}
	})

	t.Run("missing clients on PATH error", func(t *testing.T) {
		t.Setenv("PATH", "")
		if err := BinariesRunnable(probeTestCtx(t)); err == nil {
			t.Fatal("BinariesRunnable() = nil with an empty PATH, want a missing-binary error")
		}
	})

	t.Run("a context without a deadline is refused", func(t *testing.T) {
		if err := BinariesRunnable(t.Context()); err != errNoDeadline {
			t.Errorf("BinariesRunnable(no-deadline ctx) = %v, want errNoDeadline", err)
		}
	})
}

// Probe must not report version_mismatch when the client major cannot be
// resolved: a non-resolvable client (clientMajorCached 0) skips the
// comparison rather than fabricating a mismatch.
func TestProbeUnknownClientMajorSkipsVersionCheck(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, portStr, _ := net.SplitHostPort(l.Addr().String())
	port, _ := strconv.Atoi(portStr)

	tool := New("/secrets/.pgpass")
	tool.dumpBin = filepath.Join(t.TempDir(), "no-such-pg_dump") // --version fails -> clientMajor 0
	tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\necho 990000\n")    // server major 99

	major, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
	if kind != dump.FailNone {
		t.Fatalf("Probe kind = %v, want FailNone (unknown client major must not fabricate a mismatch)", kind)
	}
	if perr != nil {
		t.Errorf("Probe err = %v, want nil", perr)
	}
	if major != 99 {
		t.Errorf("Probe serverMajor = %d, want 99", major)
	}
}

// Tool.Dump streams pg_dump stdout into w and returns exit 0 on success; a
// clean non-zero exit returns the code plus diagnose's reading of stderr.
func TestDumpStreamsAndClassifiesExit(t *testing.T) {
	t.Run("ok streams stdout and exits zero", func(t *testing.T) {
		tool := New("/secrets/.pgpass")
		tool.dumpBin = fakePsqlBin(t, "#!/bin/sh\nprintf 'PGDMP-data'\nexit 0\n")
		var buf bytes.Buffer
		code, diagnosis, err := tool.Dump(probeTestCtx(t), dump.Conn{Host: "h", Port: 5432, DBName: "db", User: "u"}, &buf)
		if err != nil || code != 0 {
			t.Fatalf("Dump = (%d, %q, %v), want (0, _, nil)", code, diagnosis, err)
		}
		if buf.String() != "PGDMP-data" {
			t.Fatalf("stdout = %q, want the streamed archive bytes", buf.String())
		}
	})

	t.Run("clean non-zero exit returns code and the stderr diagnosis", func(t *testing.T) {
		tool := New("/secrets/.pgpass")
		tool.dumpBin = fakePsqlBin(t, "#!/bin/sh\necho 'pg_dump: error: connection to server at \"h\", port 5432 failed: Connection refused' >&2\nexit 1\n")
		var buf bytes.Buffer
		code, diagnosis, err := tool.Dump(probeTestCtx(t), dump.Conn{Host: "h", Port: 5432, DBName: "db", User: "u"}, &buf)
		if err != nil {
			t.Fatalf("Dump err = %v, want nil for a clean non-zero exit", err)
		}
		if code != 1 || diagnosis != "pg_dump: could not connect to the server" {
			t.Fatalf("Dump = (%d, %q), want (1, %q)", code, diagnosis, "pg_dump: could not connect to the server")
		}
	})

	t.Run("a failure after a long warning keeps its reading", func(t *testing.T) {
		tool := New("/secrets/.pgpass")
		tool.dumpBin = fakePsqlBin(t, "#!/bin/sh\necho 'pg_dump: warning: "+strings.Repeat("x", 4096)+"' >&2\n"+
			"echo 'pg_dump: error: connection to server at \"h\", port 5432 failed: Connection refused' >&2\nexit 1\n")
		code, diagnosis, err := tool.Dump(probeTestCtx(t), dump.Conn{Host: "h", Port: 5432, DBName: "db", User: "u"}, io.Discard)
		if err != nil || code != 1 || diagnosis != "pg_dump: could not connect to the server" {
			t.Fatalf("Dump = (%d, %q, %v), want (1, %q, nil)", code, diagnosis, err, "pg_dump: could not connect to the server")
		}
	})

	t.Run("a pg_dump the image cannot run is an error, not an exit", func(t *testing.T) {
		for _, tc := range []struct {
			body, want string
		}{
			{"echo 'Error relocating /usr/bin/pg_dump: PQclear: symbol not found' >&2\nexit 127", "pg_dump: a client library failed to load (symbol not found), so the image is broken"},
			{"echo 'pg_dump: error: permission denied for schema public' >&2\nexit 126", "pg_dump exited 126"},
		} {
			tool := New("/secrets/.pgpass")
			tool.dumpBin = fakePsqlBin(t, "#!/bin/sh\n"+tc.body+"\n")
			code, diagnosis, err := tool.Dump(probeTestCtx(t), dump.Conn{Host: "h", Port: 5432, DBName: "db", User: "u"}, io.Discard)
			if code != 0 || diagnosis != "" || err == nil || err.Error() != tc.want {
				t.Errorf("Dump = (%d, %q, %v), want (0, \"\", %q)", code, diagnosis, err, tc.want)
			}
		}
	})

	t.Run("a pg_dump the deadline stopped returns the context's error", func(t *testing.T) {
		tool := New("/secrets/.pgpass")
		tool.dumpBin = fakePsqlBin(t, "#!/bin/sh\nexec sleep 10\n")
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		code, _, err := tool.Dump(ctx, dump.Conn{Host: "h", Port: 5432, DBName: "db", User: "u"}, io.Discard)
		if code != 0 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Dump = (%d, %v), want (0, an error matching context.DeadlineExceeded)", code, err)
		}
	})
}

// diagnose reads stderr by class only.
func TestDiagnose(t *testing.T) {
	tests := []struct{ name, stderr, want string }{
		{name: "empty", stderr: "", want: "psql exited 2"},
		{name: "unrecognized text", stderr: "psql: error: something new", want: "psql exited 2"},
		{
			name:   "stale password from the file",
			stderr: "psql: error: connection to server at \"h\" (10.0.0.1), port 5432 failed: FATAL:  password authentication failed for user \"u\"\npassword retrieved from file \"/x/.pgpass\"",
			want:   "psql: the server refused the password from the password file (check the role's line in PGPASSFILE)",
		},
		{
			name: "a password-file warning alone is no reading", stderr: "WARNING: password file \"/x\" has group or world access; permissions should be u=rw (0600) or less",
			want: "psql exited 2",
		},
		{
			name:   "no password supplied",
			stderr: "psql: error: connection to server at \"h\" (10.0.0.1), port 5432 failed: fe_sendauth: no password supplied",
			want:   "psql: the server asked for a password and neither PGPASSWORD nor a usable PGPASSFILE gave one for this host, port, database and role (check PGPASSFILE's line, owner and mode 0600)",
		},
		{
			name: "missing database", stderr: "psql: error: connection to server at \"h\", port 5432 failed: FATAL:  database \"db\" does not exist",
			want: "psql: the database does not exist",
		},
		{name: "missing role", stderr: "FATAL:  role \"u\" does not exist", want: "psql: the role does not exist"},
		{
			name: "refused PGOPTIONS value", stderr: "connection to server at \"h\", port 5432 failed: FATAL:  invalid value for parameter \"work_mem\": \"secret\"",
			want: "psql: the server refused an option from PGOPTIONS",
		},
		{
			name: "TLS key file", stderr: "psql: error: could not open private key file \"/k/secret.key\": Permission denied",
			want: "psql: the TLS connection setup failed (check the PGSSL settings and their files)",
		},
		{
			name:   "lost connection while dumping a table named certificates",
			stderr: "pg_dump: error: Dumping the contents of table \"certificates\" failed: PQgetResult() failed.\npg_dump: detail: Error message from server: server closed the connection unexpectedly",
			want:   "psql: the server closed the connection",
		},
		{
			name: "unresolved host named certificates-db", stderr: "psql: error: could not translate host name \"certificates-db\" to address: Name or service not known",
			want: "psql: could not resolve the host name",
		},
		{
			name: "refused connection", stderr: "psql: error: connection to server at \"h\", port 5432 failed: Connection refused",
			want: "psql: could not connect to the server",
		},
		{
			name: "role may not set a PGOPTIONS parameter", stderr: "connection to server at \"h\", port 5432 failed: FATAL:  permission denied to set parameter \"log_statement\"",
			want: "psql: the server refused an option from PGOPTIONS",
		},
		{
			name: "PGOPTIONS parameter needing a restart", stderr: "connection to server at \"h\", port 5432 failed: FATAL:  parameter \"shared_buffers\" cannot be changed without restarting the server",
			want: "psql: the server refused an option from PGOPTIONS",
		},
		{
			name: "no client slot", stderr: "connection to server at \"h\", port 5432 failed: FATAL:  sorry, too many clients already",
			want: "psql: the server has no free connection slot",
		},
		{
			name: "pg_hba.conf reject line", stderr: "connection to server at \"h\", port 5432 failed: FATAL:  pg_hba.conf rejects connection for host \"10.0.0.2\", user \"u\", database \"db\"",
			want: "psql: the server's pg_hba.conf rejects this client",
		},
		{
			name: "unlisted server FATAL", stderr: "connection to server at \"h\", port 5432 failed: FATAL:  something new",
			want: "psql exited 2",
		},
		{
			name: "a loader line is no server reading", stderr: "Error relocating /usr/bin/psql: PQconnectdbParams: symbol not found",
			want: "psql exited 2",
		},
		{
			name: "an unclosed quote blanks to the line's end", stderr: "WARNING: password file \"/x/permission denied/y has group or world access",
			want: "psql exited 2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := diagnose("psql", 2, tc.stderr); got != tc.want {
				t.Errorf("diagnose() = %q, want %q", got, tc.want)
			}
		})
	}
}

// pg_dump's reading comes from the last failure it printed: a warning
// before it, an earlier address's failure and the echo of the failed query
// never decide, and a detail line from the server does.
func TestDiagnoseReadsPgDumpsLastFailure(t *testing.T) {
	const password = "pg_dump: password authentication failed (check the role's password in PGPASSWORD or PGPASSFILE)"
	tests := []struct{ name, stderr, want string }{
		{
			name:   "a version mismatch with its detail line",
			stderr: "pg_dump: error: aborting because of server version mismatch\npg_dump: detail: server version: 19.0; pg_dump version: 18.1",
			want:   "pg_dump: server version mismatch (the client is older than the server, so bump the pg-autodump image)",
		},
		{
			name:   "a refused lock with its query",
			stderr: "pg_dump: error: query failed: ERROR:  permission denied for table t\npg_dump: detail: Query was: LOCK TABLE public.t IN ACCESS SHARE MODE",
			want:   "pg_dump: permission denied (the role lacks a privilege the dump needs)",
		},
		{
			name:   "a password-file warning before a refused password",
			stderr: "WARNING: password file \"/x/.pgpass\" has group or world access; permissions should be u=rw (0600) or less\npg_dump: error: connection to server at \"h\" (10.0.0.1), port 5432 failed: FATAL:  password authentication failed for user \"u\"",
			want:   password,
		},
		{
			name:   "a warning before pg_dump's own error",
			stderr: "WARNING:  permission denied to set parameter \"log_statement\"\npg_dump: error: query failed: ERROR:  canceling statement due to statement timeout\npg_dump: detail: Query was: SELECT 1",
			want:   "pg_dump: the server cancelled a query at statement_timeout",
		},
		{
			name:   "a COPY timeout read from the server's message",
			stderr: "pg_dump: error: Dumping the contents of table \"t\" failed: PQgetResult() failed.\npg_dump: detail: Error message from server: ERROR:  canceling statement due to statement timeout\npg_dump: detail: Command was: COPY public.t (\"a\nno pg_hba.conf entry b\") TO stdout;",
			want:   "pg_dump: the server cancelled a query at statement_timeout",
		},
		{
			name:   "a query echo that reads as another failure",
			stderr: "pg_dump: error: query failed: ERROR:  permission denied for table t\npg_dump: detail: Query was: LOCK TABLE public.\"a\nconnection to server out of memory\" IN ACCESS SHARE MODE",
			want:   "pg_dump: permission denied (the role lacks a privilege the dump needs)",
		},
		{
			name:   "the address tried last decides",
			stderr: "pg_dump: error: connection to server at \"h\" (::1), port 5432 failed: Connection refused\n\tIs the server running on that host and accepting TCP/IP connections?\nconnection to server at \"h\" (10.0.0.1), port 5432 failed: FATAL:  password authentication failed for user \"u\"",
			want:   password,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := diagnose("pg_dump", 1, tc.stderr); got != tc.want {
				t.Errorf("diagnose() = %q, want %q", got, tc.want)
			}
		})
	}
}

// A probe exit takes the kind of the reading that names its failure: FailAuth
// for a refusal of the role or its credentials or a missing database,
// FailConnect for libpq's own connect failures, FailOther for anything else,
// with the fixed reading as the error. The stderr lines are libpq's and the
// server's own wording (PostgreSQL 18), and every diagnostics entry has one.
func TestProbeKindFollowsTheReading(t *testing.T) {
	const at = "psql: error: connection to server at \"h\" (10.0.0.1), port 5432 failed: "
	const fileWarning = "WARNING: password file \"/x\" has group or world access; permissions should be u=rw (0600) or less\n"
	auth, connect, other := dump.FailAuth, dump.FailConnect, dump.FailOther
	tests := []struct {
		name, stderr, want string
		kind               dump.FailKind
	}{
		{"no pg_hba.conf entry", at + "FATAL:  no pg_hba.conf entry for host \"10.0.0.2\", user \"u\", database \"db\", no encryption", "the server's pg_hba.conf has no entry for this client", auth},
		{"pg_hba.conf reject", at + "FATAL:  pg_hba.conf rejects connection for host \"10.0.0.2\", user \"u\", database \"db\", no encryption", "the server's pg_hba.conf rejects this client", auth},
		{"missing database", at + "FATAL:  database \"db\" does not exist", "the database does not exist", auth},
		{"missing role", at + "FATAL:  role \"u\" does not exist", "the role does not exist", auth},
		{"no LOGIN", at + "FATAL:  role \"u\" is not permitted to log in", "the role may not log in (it lacks the LOGIN attribute)", auth},
		{"no CONNECT privilege", at + "FATAL:  permission denied for database \"db\"\nDETAIL:  User does not have CONNECT privilege.", "the role may not connect to this database (it lacks the CONNECT privilege)", auth},
		{"refused PGOPTIONS", at + "FATAL:  invalid value for parameter \"work_mem\": \"x\"", "the server refused an option from PGOPTIONS", other},
		{"another privilege", "ERROR:  permission denied for schema public", "permission denied (the role lacks a privilege the dump needs)", other},
		{"server version mismatch", "pg_dump: error: aborting because of server version mismatch", "server version mismatch (the client is older than the server, so bump the pg-autodump image)", other},
		{"statement timeout", "ERROR:  canceling statement due to statement timeout", "the server cancelled a query at statement_timeout", other},
		{"role connection limit", at + "FATAL:  too many connections for role \"u\"", "the role has reached its connection limit", other},
		{"database connection limit", at + "FATAL:  too many connections for database \"db\"", "the database has reached its connection limit", other},
		{"no free slot", at + "FATAL:  sorry, too many clients already", "the server has no free connection slot", other},
		{"server starting up", at + "FATAL:  the database system is starting up", "the server is starting up, shutting down or in recovery", other},
		{"stale CA", at + "SSL error: certificate verify failed", "the TLS connection setup failed (check the PGSSL settings and their files)", other},
		{"certificate host name", at + "server certificate for \"db.example\" does not match host name \"h\"", "the TLS connection setup failed (check the PGSSL settings and their files)", other},
		{"closed connection", at + "server closed the connection unexpectedly", "the server closed the connection", other},
		{"out of memory", "psql: error: out of memory", "out of memory", other},
		{"unresolved host", "psql: error: could not translate host name \"db\" to address: Name or service not known", "could not resolve the host name", connect},
		{"connect timeout", at + "timeout expired", "the connection setup timed out (check connect_timeout or PGCONNECT_TIMEOUT)", connect},
		{"refused connection", at + "Connection refused\n\tIs the server running on that host and accepting TCP/IP connections?", "could not connect to the server", connect},
		{"password from the file", at + "FATAL:  password authentication failed for user \"u\"\npassword retrieved from file \"/x/.pgpass\"", "the server refused the password from the password file (check the role's line in PGPASSFILE)", auth},
		{"no client certificate", at + "FATAL:  connection requires a valid client certificate", "the server requires a valid client certificate (check PGSSLCERT and PGSSLKEY)", auth},
		{"unusable password file", fileWarning + at + "fe_sendauth: no password supplied", "the server asked for a password and neither PGPASSWORD nor a usable PGPASSFILE gave one for this host, port, database and role (check PGPASSFILE's line, owner and mode 0600)", auth},
		{"refused password", at + "FATAL:  password authentication failed for user \"u\"", "password authentication failed (check the role's password in PGPASSWORD or PGPASSFILE)", auth},
		{"refused certificate", at + "FATAL:  certificate authentication failed for user \"u\"", "the server refused the role's authentication (check the method pg_hba.conf sets for this client)", auth},
		{"no password", at + "fe_sendauth: no password supplied", "the server asked for a password and neither PGPASSWORD nor a usable PGPASSFILE gave one for this host, port, database and role (check PGPASSFILE's line, owner and mode 0600)", auth},
		{"a password-file warning before a TLS failure", fileWarning + at + "SSL error: certificate verify failed", "the TLS connection setup failed (check the PGSSL settings and their files)", other},
		{"a password-file warning before an unlisted FATAL", fileWarning + at + "FATAL:  database \"db\" is not currently accepting connections", "", other},
		{"a refused address before a refused password", "psql: error: connection to server at \"h\" (::1), port 5432 failed: Connection refused\n\tIs the server running on that host and accepting TCP/IP connections?\n" + at + "FATAL:  password authentication failed for user \"u\"", "password authentication failed (check the role's password in PGPASSWORD or PGPASSFILE)", auth},
		{"a quoted path that reads as a privilege", at + "FATAL:  password authentication failed for user \"u\"\npassword retrieved from file \"/permission denied/.pgpass\"", "the server refused the password from the password file (check the role's line in PGPASSFILE)", auth},
		{"a quoted value that reads as a CONNECT refusal", at + "FATAL:  invalid value for parameter \"work_mem\": \"permission denied for database\"", "the server refused an option from PGOPTIONS", other},
		{"unlisted FATAL", at + "FATAL:  something new", "", other},
		{"a refused address before an unlisted FATAL", "psql: error: connection to server at \"h\" (::1), port 5432 failed: Connection refused\n\tIs the server running on that host and accepting TCP/IP connections?\nconnection to server at \"h\" (10.0.0.1), port 5432 failed: FATAL:  database \"db\" is not currently accepting connections", "", other},
		{"a later host's lookup failure", at + "FATAL:  role \"u\" does not exist\ncould not translate host name \"h2\" to address: Name or service not known", "could not resolve the host name", connect},
		{"a role setting's warning before a query error", "WARNING:  permission denied to set parameter \"log_statement\"\nERROR:  canceling statement due to statement timeout", "the server cancelled a query at statement_timeout", other},
		{"a role setting's warning before an unlisted FATAL", "WARNING:  permission denied to set parameter \"log_statement\"\nFATAL:  terminating connection due to administrator command", "", other},
		{"a connection lost during the query", "server closed the connection unexpectedly\n\tThis probably means the server terminated abnormally\n\tbefore or while processing the request.\nconnection to server was lost", "the server closed the connection", other},
		{"a warning before psql's own error", "WARNING:  permission denied to set parameter \"log_statement\"\n" + at + "FATAL:  the database system is starting up", "the server is starting up, shutting down or in recovery", other},
		{"table order decides within the failure", at + "FATAL:  role \"u\" does not exist\npassword retrieved from file \"/x/.pgpass\"", "the role does not exist", auth},
	}
	conn := dump.Conn{Host: "127.0.0.1", Port: localPort(t), DBName: "db", User: "u"}
	read := map[string]bool{}
	for _, tc := range tests {
		read[tc.want] = true
		t.Run(tc.name, func(t *testing.T) {
			tool := New("/secrets/.pgpass")
			tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\nprintf '%s\\n' \"$STDERR_LINE\" >&2\nexit 2\n")
			t.Setenv("STDERR_LINE", tc.stderr)
			_, kind, perr := tool.Probe(probeTestCtx(t), conn)
			want := "psql probe exited 2"
			if tc.want != "" {
				want = "psql probe: " + tc.want
			}
			if kind != tc.kind || perr == nil || perr.Error() != want {
				t.Fatalf("Probe = (%v, %v), want (%v, %q)", kind, perr, tc.kind, want)
			}
		})
	}
	for _, d := range diagnostics {
		if !read[d.text] {
			t.Errorf("no case reads %q, so its kind is unchecked", d.text)
		}
	}
}

// localPort returns the port of a listener that lives until the test ends,
// so Probe's dial succeeds.
func localPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l.Addr().(*net.TCPAddr).Port
}

// No stderr byte from psql or pg_dump reaches Probe's error, Dump's diagnosis or
// any field of the orchestrator's log, whatever libpq or the server quotes:
// a password-file path across two lines, a PGOPTIONS value, a TLS key path,
// or phrase-free text the stderr cap cuts inside a marker or on a newline.
func TestDiagnosticsNeverCarryStderr(t *testing.T) {
	const marker = "credential-marker-7c2e"
	fill := func(n int) string { return "head -c " + strconv.Itoa(n) + " /dev/zero | tr '\\0' x >&2\n" }
	tests := []struct {
		name, passFile, body, want string
		kind                       dump.FailKind
	}{
		{
			name: "password-file path across two lines", passFile: "/run/keys/\n" + marker, kind: dump.FailAuth,
			body: "echo 'FATAL:  password authentication failed for user \"u\"' >&2\n" +
				"printf 'password retrieved from file \"/run/keys/\\n" + marker + "\"\\n' >&2\n",
			want: "the server refused the password from the password file (check the role's line in PGPASSFILE)",
		},
		{
			name: "PGOPTIONS value quoted by the server", passFile: "/secrets/.pgpass", kind: dump.FailOther,
			body: "echo 'connection to server at \"h\", port 5432 failed: FATAL:  invalid value for parameter \"work_mem\": \"" + marker + "\"' >&2\n",
			want: "the server refused an option from PGOPTIONS",
		},
		{
			name: "TLS private key path", passFile: "/secrets/.pgpass", kind: dump.FailOther,
			body: "echo 'could not open private key file \"/keys/" + marker + ".key\": Permission denied' >&2\n",
			want: "the TLS connection setup failed (check the PGSSL settings and their files)",
		},
		{
			name: "cap cuts inside a marker", passFile: "/secrets/.pgpass", kind: dump.FailOther,
			body: fill(stderrCap-8) + "printf '" + marker + "' >&2\n",
		},
		{
			name: "cap falls on a newline", passFile: "/secrets/.pgpass", kind: dump.FailOther,
			body: fill(stderrCap-1) + "printf '\\n' >&2\nprintf '" + marker + "\\n' >&2\n",
		},
	}
	for _, tc := range tests {
		check := func(t *testing.T, tool, got string) {
			t.Helper()
			if strings.Contains(got, marker) {
				t.Errorf("%s diagnostic carries the stderr marker", tool)
			}
			want := tool + " exited 1"
			if tc.want != "" {
				want = tool + ": " + tc.want
			}
			if got != want && !strings.Contains(got, marker) {
				t.Errorf("%s diagnostic = %q, want %q", tool, got, want)
			}
		}
		failing := "#!/bin/sh\n" + tc.body + "exit 1\n"
		pgDump := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'pg_dump (PostgreSQL) 18.0'; exit 0; fi\n" + tc.body + "exit 1\n"
		conn := dump.Conn{Host: "127.0.0.1", Port: localPort(t), DBName: "db", User: "u"}

		t.Run(tc.name+"/probe", func(t *testing.T) {
			tool := New(tc.passFile)
			tool.psqlBin = fakePsqlBin(t, failing)
			_, kind, perr := tool.Probe(probeTestCtx(t), conn)
			if kind != tc.kind || perr == nil {
				t.Fatalf("Probe kind = %v, err nil = %t, want %v with an error", kind, perr == nil, tc.kind)
			}
			check(t, "psql probe", perr.Error())
		})

		t.Run(tc.name+"/dump", func(t *testing.T) {
			tool := New(tc.passFile)
			tool.dumpBin = fakePsqlBin(t, pgDump)
			code, diagnosis, err := tool.Dump(probeTestCtx(t), conn, io.Discard)
			if err != nil || code != 1 {
				t.Fatalf("Dump code = %d, err nil = %t, want 1 and nil", code, err == nil)
			}
			check(t, "pg_dump", diagnosis)
		})

		for _, stage := range []string{"probe", "dump"} {
			t.Run(tc.name+"/log after a failed "+stage, func(t *testing.T) {
				tool := New(tc.passFile)
				tool.dumpBin = fakePsqlBin(t, pgDump)
				tool.psqlBin = fakePsqlBin(t, failing)
				if stage == "dump" {
					tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\necho 180000\n")
				}
				logger, rec := capture.New()
				res := dump.New(&dump.Params{
					PG: tool, Logger: logger, DumpDir: t.TempDir(), DumpTimeout: 30 * time.Second, Concurrency: 1,
					Specs: []spec.DBSpec{{Host: conn.Host, Port: conn.Port, DBName: conn.DBName, User: conn.User}},
				}).Run(probeTestCtx(t))
				if len(res) != 1 || res[0].OK() {
					t.Fatalf("Run results = %d, first ok = %t, want one failed result", len(res), len(res) == 1 && res[0].OK())
				}
				if strings.Contains(res[0].Detail, marker) {
					t.Error("the result detail carries the stderr marker")
				}
				line := "dump pg_error"
				if stage == "probe" {
					line = map[dump.FailKind]string{dump.FailAuth: "dump auth_error", dump.FailOther: "dump other"}[tc.kind]
				}
				if rec.CountExact(line) != 1 {
					t.Fatalf("%d %q records, want 1, so the log check below proves nothing", rec.CountExact(line), line)
				}
				if line == "dump other" {
					want := "psql probe exited 1"
					if tc.want != "" {
						want = "psql probe: " + tc.want
					}
					detail, _ := rec.AttrValueExact(capture.Message(line), "detail")
					if _, hasErr := rec.AttrValueExact(capture.Message(line), "err"); detail != want || hasErr {
						t.Errorf("%q detail = %q, err present %t; want detail %q and no err", line, detail, hasErr, want)
					}
				}
				for _, r := range rec.Records() {
					if strings.Contains(r.Message, marker) {
						t.Errorf("log record %q carries the stderr marker in its message", r.Message)
					}
					r.Attrs(func(a slog.Attr) bool {
						if strings.Contains(a.Value.String(), marker) {
							t.Errorf("log record %q carries the stderr marker in field %s", r.Message, a.Key)
						}
						return true
					})
				}
			})
		}
	}
}

// A non-positive dial timeout disables the per-dial sub-timeout: the dial
// must fall back to the parent context, not a zero-length one, or an open
// reachable listener would misreport as connect_error.
func TestProbeNonPositiveDialTimeoutUsesParentContext(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, portStr, _ := net.SplitHostPort(l.Addr().String())
	port, _ := strconv.Atoi(portStr)

	tool := New("/secrets/.pgpass")
	tool.dialTimeout = 0                                         // disable the dial sub-timeout
	tool.dumpBin = filepath.Join(t.TempDir(), "no-such-pg_dump") // --version fails -> clientMajor 0
	tool.psqlBin = fakePsqlBin(t, "#!/bin/sh\necho 150000\n")    // reachable server, major 15

	major, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: port, DBName: "db", User: "u"})
	if kind != dump.FailNone {
		t.Fatalf("Probe kind = %v, want FailNone (a zero dial timeout must dial the open listener via the parent ctx)", kind)
	}
	if perr != nil {
		t.Errorf("Probe err = %v, want nil", perr)
	}
	if major != 15 {
		t.Errorf("Probe serverMajor = %d, want 15", major)
	}
}

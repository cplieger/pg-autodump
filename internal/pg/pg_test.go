package pg

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/dump"
)

// archiveFile is an open temp file holding content, its offset at the end, as
// a dump's staged file is when it is verified.
func archiveFile(t *testing.T, content string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "archive")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	return f
}

// VerifyTOC gives pg_restore the open archive itself on standard input, from
// its start whatever the file's offset, and no path argument: the fixture is
// unlinked first, and the fake records its standard input's device and inode,
// which a pipe or a copy would change.
func TestVerifyTOCReadsTheOpenArchiveOnStdin(t *testing.T) {
	out := filepath.Join(t.TempDir(), "seen")
	t.Setenv("PGAD_TEST_SEEN", out)
	tool := New("/secrets/.pgpass")
	tool.restoreBin = fakePsqlBin(t, "#!/bin/sh\nstat -L -c '%d:%i' /dev/stdin > \"$PGAD_TEST_SEEN.id\"\nprintf '%s|' \"$@\" > \"$PGAD_TEST_SEEN\"\ncat >> \"$PGAD_TEST_SEEN\"\n")
	f := archiveFile(t, "PGDMP-archive")
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	if err := os.Remove(f.Name()); err != nil {
		t.Fatal(err)
	}

	if err := tool.VerifyTOC(probeTestCtx(t), f); err != nil {
		t.Fatalf("VerifyTOC = %v, want nil", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := "--list|PGDMP-archive"; string(got) != want {
		t.Errorf("pg_restore saw %q, want %q: only --list, the archive on stdin from its start", got, want)
	}
	id, err := os.ReadFile(out + ".id")
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%d:%d", st.Dev, st.Ino); strings.TrimSpace(string(id)) != want {
		t.Errorf("pg_restore's standard input is %s, want the archive's own file %s", id, want)
	}
}

// An archive that cannot be rewound fails the check with an error that names
// no path.
func TestVerifyTOCRewindFailureNamesNoPath(t *testing.T) {
	f := archiveFile(t, "PGDMP")
	_ = f.Close()
	tool := New("/secrets/.pgpass")
	tool.restoreBin = fakePsqlBin(t, "#!/bin/sh\nexit 0\n")
	err := tool.VerifyTOC(probeTestCtx(t), f)
	if err == nil || strings.Contains(err.Error(), filepath.Dir(f.Name())) {
		t.Errorf("VerifyTOC(closed archive) = %v, want an error without the path", err)
	}
	if errors.Is(err, dump.ErrUnreadableArchive) {
		t.Errorf("VerifyTOC(closed archive) = %v matches ErrUnreadableArchive; pg_restore never read it", err)
	}
}

// A process group that outlives its SIGKILL is an error whatever the tool's
// exit code, so a dump is never read as a plain non-zero exit. The group is
// held by a zombie member the test reaps only after the tool returns.
func TestRunReportsAGroupThatSurvivedItsStop(t *testing.T) {
	saved := newCommand
	newCommand = scheduler.NewCommandRunner(50 * time.Millisecond)
	t.Cleanup(func() { newCommand = saved })

	tool := New("/secrets/.pgpass")
	path := filepath.Join(t.TempDir(), "archive")
	t.Setenv("PGAD_TEST_SYNC", path)
	tool.restoreBin = fakePsqlBin(t, "#!/bin/sh\necho $$ > \"$PGAD_TEST_SYNC.pid\"\n"+
		"while [ ! -e \"$PGAD_TEST_SYNC.go\" ]; do sleep 0.01; done\nexit 3\n")

	members := make(chan *exec.Cmd, 1)
	go func() {
		var leader int
		for deadline := time.Now().Add(10 * time.Second); leader == 0; {
			if time.Now().After(deadline) {
				t.Errorf("the fake pg_restore wrote no %s.pid within 10s", path)
				members <- nil
				_ = os.WriteFile(path+".go", nil, 0o600)
				return
			}
			time.Sleep(10 * time.Millisecond)
			raw, _ := os.ReadFile(path + ".pid")
			leader, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		member := exec.Command("true")
		member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: leader}
		if err := member.Start(); err != nil {
			t.Errorf("Start(group member) failed: %v", err)
			member = nil
		}
		members <- member
		_ = os.WriteFile(path+".go", nil, 0o600)
	}()

	err := tool.VerifyTOC(probeTestCtx(t), archiveFile(t, "PGDMP"))
	if member := <-members; member != nil {
		_ = member.Wait()
	}
	if !errors.Is(err, scheduler.ErrGroupSurvived) || errors.Is(err, dump.ErrUnreadableArchive) {
		t.Fatalf("VerifyTOC err = %v, want one matching scheduler.ErrGroupSurvived and not ErrUnreadableArchive", err)
	}
}

// A client that a signal ended, as the out-of-memory killer does, is never
// its own failure: no auth, no pg_dump exit, no refused archive.
func TestASignalIsNoClientFailure(t *testing.T) {
	for sig, name := range map[string]string{"KILL": "killed", "TERM": "terminated"} {
		t.Run(sig, func(t *testing.T) {
			script := "#!/bin/sh\nkill -" + sig + " $$\n"
			tool := New("/secrets/.pgpass")
			tool.psqlBin, tool.dumpBin, tool.restoreBin = fakePsqlBin(t, script), fakePsqlBin(t, script), fakePsqlBin(t, script)

			signalled := "ended by a signal (signal: " + name + ")"
			_, kind, perr := tool.Probe(probeTestCtx(t), dump.Conn{Host: "127.0.0.1", Port: localPort(t), DBName: "db", User: "u"})
			if want := "psql probe: " + signalled; kind != dump.FailNone || !errors.Is(perr, errSignalled) || perr.Error() != want {
				t.Errorf("Probe = (%v, %v), want (FailNone, %q)", kind, perr, want)
			}
			code, diagnosis, derr := tool.Dump(probeTestCtx(t), dump.Conn{Host: "h", Port: 5432, DBName: "db", User: "u"}, io.Discard)
			if want := "pg_dump: " + signalled; code != 0 || diagnosis != "" || !errors.Is(derr, errSignalled) || derr.Error() != want {
				t.Errorf("Dump = (%d, %q, %v), want (0, \"\", %q)", code, diagnosis, derr, want)
			}
			verr := tool.VerifyTOC(probeTestCtx(t), archiveFile(t, "PGDMP"))
			if want := "pg_restore --list: " + signalled; !errors.Is(verr, errSignalled) || errors.Is(verr, dump.ErrUnreadableArchive) || verr.Error() != want {
				t.Errorf("VerifyTOC = %v, want %q, not ErrUnreadableArchive", verr, want)
			}
		})
	}
}

// A surviving psql group is never auth, whatever psql printed: its error
// reaches the orchestrator as it is.
func TestProbeFailureGroupSurvivedIsNotAuth(t *testing.T) {
	survived := fmt.Errorf("wrapped: %w", scheduler.ErrGroupSurvived)

	kind, err := probeFailure(1, survived, "FATAL: password authentication failed")
	if kind != dump.FailNone || !errors.Is(err, scheduler.ErrGroupSurvived) {
		t.Fatalf("probeFailure = (%v, %v), want (FailNone, an error matching ErrGroupSurvived)", kind, err)
	}
}

func TestParseMajor(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want int
	}{
		{name: "standard pg_dump line", in: "pg_dump (PostgreSQL) 18.1", want: 18},
		{name: "debian build suffix", in: "pg_dump (PostgreSQL) 17.4 (Debian 17.4-1)", want: 17},
		{name: "bare server line", in: "PostgreSQL 16.2", want: 16},
		{name: "empty string", in: "", want: 0},
		{name: "no digit token", in: "no version here", want: 0},
		{name: "leading v prefix has no digit run", in: "v18.1", want: 0},
		{name: "whitespace padded", in: "   18.3   ", want: 18},
		{name: "all-digit token reaches end of token", in: "18", want: 18},
		{name: "leading run includes an internal zero (major 10)", in: "pg_dump (PostgreSQL) 10.4", want: 10},
		{name: "leading run includes a nine (major 9)", in: "9.6", want: 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseMajor(tt.in); got != tt.want {
				t.Errorf("parseMajor(%q) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestBoundedBuffer(t *testing.T) {
	t.Run("under cap stores all and reports the full write", func(t *testing.T) {
		b := &boundedBuffer{max: 10}
		n, err := b.Write([]byte("abc"))
		if n != 3 || err != nil {
			t.Fatalf("Write(\"abc\") = (%d, %v), want (3, nil)", n, err)
		}
		if b.String() != "abc" {
			t.Errorf("String() = %q, want %q", b.String(), "abc")
		}
	})

	t.Run("over cap truncates content but still reports the full write", func(t *testing.T) {
		b := &boundedBuffer{max: 4}
		n, err := b.Write([]byte("abcdefgh"))
		if n != 8 || err != nil {
			t.Fatalf("Write(8 bytes) = (%d, %v), want (8, nil)", n, err)
		}
		if b.String() != "abcd" {
			t.Errorf("String() = %q, want %q (capped at max)", b.String(), "abcd")
		}
	})

	t.Run("accumulates across writes and stops at cap", func(t *testing.T) {
		b := &boundedBuffer{max: 4}
		_, _ = b.Write([]byte("ab"))
		n, _ := b.Write([]byte("cdef"))
		if n != 4 {
			t.Fatalf("second Write reported %d, want 4 (always the full input length)", n)
		}
		if b.String() != "abcd" {
			t.Errorf("String() = %q, want %q", b.String(), "abcd")
		}
	})

	t.Run("zero cap stores nothing but never blocks the writer", func(t *testing.T) {
		b := &boundedBuffer{max: 0}
		n, err := b.Write([]byte("x"))
		if n != 1 || err != nil {
			t.Fatalf("Write(\"x\") = (%d, %v), want (1, nil)", n, err)
		}
		if b.String() != "" {
			t.Errorf("String() = %q, want empty", b.String())
		}
	})
}

func TestChildEnv(t *testing.T) {
	// A runner's own value must not decide the result: exec keeps the last
	// entry of a repeated key, so only the last one counts.
	t.Setenv("PGPASSFILE", "/runner/inherited-passfile")
	env := New("/secrets/.pgpass").childEnv()
	var last string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PGPASSFILE="); ok {
			last = v
		}
	}
	// The inherited environment can hold a CI token: name only the
	// mismatched key, never print env.
	if last != "/secrets/.pgpass" {
		t.Error("childEnv() last PGPASSFILE entry is not /secrets/.pgpass")
	}
}

func TestPGToolRejectsDeadlinelessContext(t *testing.T) {
	tool := New("/secrets/.pgpass")
	conn := dump.Conn{Host: "h", Port: 5432, DBName: "db", User: "u"}

	if _, _, err := tool.Dump(t.Context(), conn, io.Discard); err != errNoDeadline {
		t.Errorf("Dump(no-deadline ctx) err = %v, want errNoDeadline", err)
	}
	if err := tool.VerifyTOC(t.Context(), archiveFile(t, "PGDMP")); err != errNoDeadline {
		t.Errorf("VerifyTOC(no-deadline ctx) err = %v, want errNoDeadline", err)
	}
	if _, _, err := tool.Probe(t.Context(), conn); err != errNoDeadline {
		t.Errorf("Probe(no-deadline ctx) err = %v, want errNoDeadline", err)
	}
}

// The dial timeout is what separates a definitive connect_error from a slow host.
func TestNewConfiguresDialTimeout(t *testing.T) {
	if got := New("/secrets/.pgpass").dialTimeout; got != 5*time.Second {
		t.Errorf("New(...).dialTimeout = %v, want 5s", got)
	}
}

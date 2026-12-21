package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/pg-autodump/internal/config"
)

// countLines counts the lines of out that hold every one of subs.
func countLines(out string, subs ...string) int {
	n := 0
	for line := range strings.Lines(out) {
		if hasLineWith(line, subs...) {
			n++
		}
	}
	return n
}

// assertNoCycleDir fails when the cycle folder exists: a start the stop ended
// before its cycle setup creates none.
func assertNoCycleDir(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the cycle folder exists after a start the stop ended before its cycle setup (stat error %v)", err)
	}
}

// validServeEnv configures a start that passes every step before the bind,
// which an address that is not one fails.
func validServeEnv(t *testing.T) map[string]string {
	return map[string]string{"DB_SPECS": "h:5432:db:u", "DUMP_DIR": t.TempDir(), "LISTEN_ADDR": "not-an-address"}
}

// badTokenEnv is validServeEnv with an AUTH_TOKEN the configuration refuses.
func badTokenEnv(t *testing.T) map[string]string {
	env := validServeEnv(t)
	env["AUTH_TOKEN"] = "not a token68 token"
	return env
}

// TestRunServer_aStopEndsTheStartAsAShutdown pins serve's stop rule ("the stop
// wins"): once a stop has landed, a failing configuration step, or the check
// after the boot preflight, ends the start with exactly one INFO shutting down
// line, exit 0 and no ERROR line, before the cycle setup touches anything.
// Without a stop each step refuses the start, so each case reaches its step.
// Not t.Parallel: os.Stderr, slog's default and PATH are process-global.
func TestRunServer_aStopEndsTheStartAsAShutdown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     func(t *testing.T) map[string]string
		setup   func(t *testing.T)
		stopped bool
		refusal string // the ERROR line without a stop
	}{
		{name: "configuration after a stop", env: badTokenEnv, stopped: true},
		{name: "the boot preflight after a stop", env: validServeEnv, stopped: true},
		{name: "configuration without a stop", env: badTokenEnv, refusal: "invalid configuration; refusing to start"},
		{name: "cycle coordination without a stop", env: validServeEnv, setup: func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "not-a-folder")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cycleDir = filepath.Join(file, "pg-autodump")
		}, refusal: "cycle coordination unavailable; refusing to start"},
		{name: "bind without a stop", env: validServeEnv, refusal: "bind failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := useCycleDir(t)
			fakeClientPATH(t)
			env := lookupFrom(tc.env(t))
			if tc.setup != nil {
				tc.setup(t)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.stopped {
				cancel()
			}
			var code int
			out := stderrOf(t, func() { code = runServer(ctx, cancel, env) })
			if !tc.stopped {
				if code != 1 || !hasLineWith(out, "level=ERROR", tc.refusal) {
					t.Fatalf("serve = %d, want 1 and an ERROR %q line; log:\n%s", code, tc.refusal, out)
				}
				return
			}
			if n := countLines(out, "level=INFO", "shutting down"); code != 0 || n != 1 {
				t.Errorf("serve after a stop = %d with %d shutting down lines, want 0 and 1; log:\n%s", code, n, out)
			}
			if strings.Contains(out, "level=ERROR") {
				t.Errorf("serve after a stop logged an ERROR line; log:\n%s", out)
			}
			assertNoCycleDir(t, dir)
		})
	}
}

// TestRunServer_aStopDuringTheBindIsAShutdown stops serve while httpserver.Listen
// waits out a port in use: the start ends as a shutdown once the stop lands,
// not when the retry window closes. PATH holds no client tool, so the preflight
// fails at once and starts no process inside the bubble. Not t.Parallel:
// os.Stderr, slog's default and PATH are process-global.
func TestRunServer_aStopDuringTheBindIsAShutdown(t *testing.T) {
	useCycleDir(t)
	t.Setenv("PATH", t.TempDir())
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	env := lookupFrom(map[string]string{"DB_SPECS": "h:5432:db:u", "DUMP_DIR": t.TempDir(), "LISTEN_ADDR": busy.Addr().String()})
	out := stderrOf(t, func() {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan int, 1)
			go func() { done <- runServer(ctx, cancel, env) }()
			synctest.Wait()
			select {
			case code := <-done:
				t.Fatalf("serve on a port in use returned %d before the stop", code)
			default:
			}
			cancel()
			synctest.Wait()
			select {
			case code := <-done:
				if code != 0 {
					t.Errorf("serve stopped during the bind = %d, want 0", code)
				}
			default:
				t.Error("serve did not end when the stop landed during the bind")
				<-done // the retry window runs out on the fake clock, so the goroutine ends
			}
		})
	})
	if n := countLines(out, "level=INFO", "shutting down"); n != 1 || strings.Contains(out, "bind failed") {
		t.Errorf("serve stopped during the bind logged %d shutting down lines, or a bind refusal; log:\n%s", n, out)
	}
	if n, pre := countLines(out, "level=ERROR"), countLines(out, "level=ERROR", "health preconditions not met"); n != pre {
		t.Errorf("serve stopped during the bind logged an ERROR line besides the preflight's; log:\n%s", out)
	}
}

// stopChildEnv marks the test binary as serve's child process, and names its
// cycle folder.
const (
	stopChildEnv    = "PG_AUTODUMP_STOP_CHILD"
	stopChildDirEnv = "PG_AUTODUMP_STOP_CHILD_CYCLE_DIR"
)

// TestServe_aRealStopSignalDuringStartUpIsAShutdown sends a real SIGTERM to
// serve, started through run's dispatch in a child process, once its start-up
// has logged its first line, while the start waits on a port in use: the
// signal is caught and the start ends with shutting down and exit 0, not by
// the signal's default action. A test of an injected context cannot see the
// signal registration.
func TestServe_aRealStopSignalDuringStartUpIsAShutdown(t *testing.T) {
	if os.Getenv(stopChildEnv) == "1" {
		cycleDir = os.Getenv(stopChildDirEnv)
		os.Exit(run([]string{"pg-autodump", "serve"}, os.LookupEnv))
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestServe_aRealStopSignalDuringStartUpIsAShutdown$")
	cmd.Env = append(os.Environ(), stopChildEnv+"=1", stopChildDirEnv+"="+filepath.Join(t.TempDir(), "pg-autodump"),
		"PATH="+t.TempDir(), "DB_SPECS=h:5432:db:u", "DUMP_DIR="+t.TempDir(), "LISTEN_ADDR="+busy.Addr().String())
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	var log bytes.Buffer
	go func() {
		lines := bufio.NewScanner(stderr)
		signalled := false
		for lines.Scan() {
			log.WriteString(lines.Text() + "\n")
			if !signalled {
				signalled = true
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
		}
		waited <- cmd.Wait()
	}()
	select {
	case err = <-waited:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		<-waited
		t.Fatalf("serve did not end within 30 s of a SIGTERM during start-up; log:\n%s", log.String())
	}
	if err != nil {
		t.Fatalf("serve after a SIGTERM during start-up ended with %v, want exit 0; log:\n%s", err, log.String())
	}
	if !hasLineWith(log.String(), "level=INFO", "shutting down") {
		t.Errorf("serve after a SIGTERM during start-up logged no shutting down line; log:\n%s", log.String())
	}
}

// TestRunOnce_aStopEndsAFailedStepAsTheStoppedRun pins run's stop rule: once a
// stop has landed, a failing configuration or preflight step ends run with the
// stopped run's WARN and exit 1, no ERROR line and no cycle setup. Without a
// stop each step refuses the run at ERROR. Not t.Parallel: os.Stderr, slog's
// default and PATH are process-global.
func TestRunOnce_aStopEndsAFailedStepAsTheStoppedRun(t *testing.T) {
	unusableDumpDir := func(t *testing.T) map[string]string { // below a regular file, so it cannot be created
		env := validServeEnv(t)
		blocker := filepath.Join(t.TempDir(), "blocker")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		env["DUMP_DIR"] = filepath.Join(blocker, "dumps")
		return env
	}
	for _, tc := range []struct {
		name    string
		env     func(t *testing.T) map[string]string
		stopped bool
		refusal string
	}{
		{name: "configuration after a stop", env: badTokenEnv, stopped: true},
		{name: "preflight after a stop", env: validServeEnv, stopped: true},
		{name: "configuration without a stop", env: badTokenEnv, refusal: "invalid configuration; refusing to run"},
		{name: "preflight without a stop", env: unusableDumpDir, refusal: "run preconditions not met; nothing dumped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := useCycleDir(t)
			fakeClientPATH(t)
			env := lookupFrom(tc.env(t))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.stopped {
				cancel()
			}
			var code int
			out := stderrOf(t, func() { code = runOnce(ctx, env) })
			if !tc.stopped {
				if code != 1 || !hasLineWith(out, "level=ERROR", tc.refusal) {
					t.Fatalf("run = %d, want 1 and an ERROR %q line; log:\n%s", code, tc.refusal, out)
				}
				return
			}
			if code != 1 || countLines(out, "level=WARN", runStoppedMsg) != 1 {
				t.Errorf("run after a stop = %d, want 1 and one stopped run WARN; log:\n%s", code, out)
			}
			if strings.Contains(out, "level=ERROR") {
				t.Errorf("run after a stop logged an ERROR line; log:\n%s", out)
			}
			assertNoCycleDir(t, dir)
		})
	}
}

// TestBootHealth_aPreflightAStopCutShortLogsNothing pins that bootHealth reports
// no failed preflight once the stop has landed, and still boots unhealthy.
func TestBootHealth_aPreflightAStopCutShortLogsNothing(t *testing.T) {
	fakeClientPATH(t)
	cfg, _, err := config.Load(lookupFrom(map[string]string{"DB_SPECS": "h:5432:db:u", "DUMP_DIR": t.TempDir()}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	if _, healthy := bootHealth(ctx, &cfg, health.NewStatus(), slog.New(slog.NewTextHandler(&out, nil))); healthy {
		t.Error("bootHealth after a stop cut the preflight short booted healthy")
	}
	if strings.Contains(out.String(), "preconditions not met") {
		t.Errorf("bootHealth after a stop logged the preflight failure; log:\n%s", out.String())
	}
}

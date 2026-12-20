package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/pg-autodump/internal/config"
)

// startStepCase is one start-up step made to fail: env configures it, setup,
// when set, breaks what the step needs, and refusal is its ERROR line.
type startStepCase struct {
	name    string
	env     func(t *testing.T) map[string]string
	setup   func(t *testing.T)
	refusal string
}

// validServeEnv configures a start that passes every step before the bind,
// which an address that is not one fails.
func validServeEnv(t *testing.T) map[string]string {
	return map[string]string{"DB_SPECS": "h:5432:db:u", "DUMP_DIR": t.TempDir(), "LISTEN_ADDR": "not-an-address"}
}

var startStepCases = []startStepCase{
	{
		name: "configuration",
		env: func(t *testing.T) map[string]string {
			env := validServeEnv(t)
			env["AUTH_TOKEN"] = "not a token68 token"
			return env
		},
		refusal: "invalid configuration",
	},
	{
		name: "cycle coordination",
		env:  validServeEnv,
		setup: func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "not-a-folder")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cycleDir = filepath.Join(file, "pg-autodump")
		},
		refusal: "cycle coordination unavailable",
	},
	{name: "bind", env: validServeEnv, refusal: "bind failed"},
}

// TestRunServer_aStopEndsAFailedStartUpStepAsAShutdown pins the stop rule of a
// start ("the stop wins"): once a stop has landed, a start-up step that fails
// ends serve with one INFO shutting down line and exit 0, and the preflight a
// stop cut short logs nothing. Without a stop the same step refuses the start,
// so each case reaches its step. Not t.Parallel: os.Stderr, slog's default and
// PATH are process-global.
func TestRunServer_aStopEndsAFailedStartUpStepAsAShutdown(t *testing.T) {
	for _, tc := range startStepCases {
		for _, stopped := range []bool{true, false} {
			t.Run(tc.name+map[bool]string{true: " after a stop", false: " without a stop"}[stopped], func(t *testing.T) {
				useCycleDir(t)
				fakeClientPATH(t)
				env := lookupFrom(tc.env(t))
				if tc.setup != nil {
					tc.setup(t)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if stopped {
					cancel()
				}
				var code int
				out := stderrOf(t, func() { code = runServer(ctx, cancel, env) })
				if !stopped {
					if code != 1 || !hasLineWith(out, "level=ERROR", tc.refusal) {
						t.Fatalf("serve with a failing %s step = %d, want 1 and an ERROR %q line; log:\n%s", tc.name, code, tc.refusal, out)
					}
					return
				}
				if code != 0 || !hasLineWith(out, "level=INFO", "shutting down") {
					t.Errorf("serve stopped at a failing %s step = %d, want 0 and an INFO shutting down line; log:\n%s", tc.name, code, out)
				}
				if strings.Contains(out, "level=ERROR") {
					t.Errorf("serve stopped at a failing %s step logged an ERROR line; log:\n%s", tc.name, out)
				}
			})
		}
	}
}

// TestRunServer_aStopDuringTheBindIsAShutdown stops serve while httpserver.Listen
// waits out a port in use: the start ends as a shutdown once the stop lands,
// not when the retry window closes. Not t.Parallel: os.Stderr, slog's default
// and PATH are process-global.
func TestRunServer_aStopDuringTheBindIsAShutdown(t *testing.T) {
	useCycleDir(t)
	fakeClientPATH(t)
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
				t.Fatal("serve did not end when the stop landed during the bind")
			}
		})
	})
	if !hasLineWith(out, "level=INFO", "shutting down") || strings.Contains(out, "bind failed") {
		t.Errorf("serve stopped during the bind logged no shutdown, or a bind refusal; log:\n%s", out)
	}
}

// TestRunOnce_aStopEndsAFailedStepAsTheStoppedRun pins run's stop rule: once a
// stop has landed, a step before the cycle that fails ends run with the stopped
// run's WARN and exit 1, never an ERROR. Not t.Parallel: os.Stderr, slog's
// default and PATH are process-global.
func TestRunOnce_aStopEndsAFailedStepAsTheStoppedRun(t *testing.T) {
	for _, tc := range []startStepCase{startStepCases[0], {name: "preflight", env: validServeEnv}} {
		t.Run(tc.name, func(t *testing.T) {
			useCycleDir(t)
			fakeClientPATH(t)
			env := lookupFrom(tc.env(t))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var code int
			out := stderrOf(t, func() { code = runOnce(ctx, env) })
			if code != 1 || !hasLineWith(out, "level=WARN", runStoppedMsg) {
				t.Errorf("run stopped at a failing %s step = %d, want 1 and the stopped run's WARN; log:\n%s", tc.name, code, out)
			}
			if strings.Contains(out, "level=ERROR") {
				t.Errorf("run stopped at a failing %s step logged an ERROR line; log:\n%s", tc.name, out)
			}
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

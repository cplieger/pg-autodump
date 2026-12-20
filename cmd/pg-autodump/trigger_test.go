package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/httpapi"
)

// Neither trigger failure before an answer prints LISTEN_ADDR's value, which
// can hold a pasted credential: both name the setting and exit 1.
func TestTriggerNeverPrintsListenAddr(t *testing.T) {
	const canary = "pgad-canary"
	cases := []struct{ name, addr, want string }{
		{"malformed", canary, "host:port"},
		{"no_answer", canary + ".invalid:9472", "POST /api/dumps/run"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var code int
			out := stderrOf(t, func() {
				code = run([]string{"pg-autodump", "trigger"}, lookupFrom(map[string]string{"LISTEN_ADDR": tc.addr}))
			})
			if code != 1 {
				t.Errorf("trigger = %d, want 1", code)
			}
			if !strings.Contains(out, "LISTEN_ADDR") || !strings.Contains(out, tc.want) {
				t.Errorf("trigger's diagnostic = %q, want it to name LISTEN_ADDR and %q", out, tc.want)
			}
			if strings.Contains(out, canary) {
				t.Errorf("trigger's diagnostic = %q carries LISTEN_ADDR's value", out)
			}
		})
	}
}

const triggerToken = "test-token"

// triggerAPI is the server runServer wires, over downPG's dumps of specs and
// requiring triggerToken.
func triggerAPI(t *testing.T, specs string) http.Handler {
	t.Helper()
	return guardedTriggerAPI(t, specs, &dump.Guard{})
}

// guardedTriggerAPI is triggerAPI whose runs take guard, so a test holding
// guard gets the server's dump_in_progress refusal.
func guardedTriggerAPI(t *testing.T, specs string, guard *dump.Guard) http.Handler {
	t.Helper()
	cfg := cycleEnv(t, specs)
	log := discardLogger()
	orch := dump.New(&dump.Params{
		PG: downPG{}, Logger: log, DumpDir: cfg.DumpDir, Specs: cfg.Specs,
		DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: 1,
	})
	srv, err := httpapi.NewServer(&httpapi.Deps{
		Trigger:      httpapi.NewTrigger(guard, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(log)), orch),
		AuthToken:    masked.NewSecret(triggerToken),
		AllowedHosts: testHosts,
		Healthz:      http.NotFoundHandler(),
		Readyz:       http.NotFoundHandler(),
		Metrics:      http.NotFoundHandler(),
		Log:          log,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler
}

// runAnswer is the server's answer to one authorised run over specs.
func runAnswer(t *testing.T, specs string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, httpapi.DumpRunPath, nil)
	req.Header.Set("Authorization", "Bearer "+triggerToken)
	rec := httptest.NewRecorder()
	triggerAPI(t, specs).ServeHTTP(rec, req)
	return rec.Result()
}

const dumpFailedRemediation = "Read the failed databases in detail and each database's 'dump <outcome>' line in pg-autodump's log, fix what failed, then run again."

// manyFailedSpecs lists 25 databases whose server refuses, then one that
// dumps.
func manyFailedSpecs() (specs, firstTwenty string) {
	var s, out strings.Builder
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&s, "down:5432:db%d:u ", i)
		if i <= 20 {
			fmt.Fprintf(&out, "down/db%d: connect_error\n", i)
		}
	}
	s.WriteString("h1:5432:app:u")
	return s.String(), out.String()
}

// reportTrigger prints a run's lines to stdout, and turns a JSON refusal
// into one stderr line naming its message, code and remediation, so an
// ofelia log shows what to do without the envelope's raw JSON. A failed run
// also lists its failed databases, at most 20, and counts the rest.
func TestReportTrigger(t *testing.T) {
	manySpecs, firstTwenty := manyFailedSpecs()
	tests := []struct {
		name             string
		answer           func(t *testing.T) *http.Response
		wantCode         int
		wantOut, wantErr string
	}{
		{
			name:     "run lines",
			answer:   func(t *testing.T) *http.Response { return runAnswer(t, "h1:5432:app:u h2:5432:app:u") },
			wantCode: 0, wantOut: "h1/app: ok (10 bytes)\nh2/app: ok (10 bytes)\n",
		},
		{
			name:     "failed run lines",
			answer:   func(t *testing.T) *http.Response { return runAnswer(t, failedSpecs) },
			wantCode: 1, wantOut: "down/app: connect_error\n",
			wantErr: "trigger: 1 of 2 databases failed (dump_failed, status 500). " + dumpFailedRemediation + "\n",
		},
		{
			name:     "over twenty failures",
			answer:   func(t *testing.T) *http.Response { return runAnswer(t, manySpecs) },
			wantCode: 1, wantOut: firstTwenty + "5 more databases failed; pg-autodump's log has a line for each\n",
			wantErr: "trigger: 25 of 26 databases failed (dump_failed, status 500). " + dumpFailedRemediation + "\n",
		},
		{
			name: "json refusal",
			answer: func(t *testing.T) *http.Response {
				guard := &dump.Guard{}
				release, ok := guard.TryAcquire(func() {})
				if !ok {
					t.Fatal("a fresh dump guard refused its first run")
				}
				t.Cleanup(release)
				req := httptest.NewRequest(http.MethodPost, httpapi.DumpRunPath, nil)
				req.Header.Set("Authorization", "Bearer "+triggerToken)
				rec := httptest.NewRecorder()
				guardedTriggerAPI(t, goodSpecs, guard).ServeHTTP(rec, req)
				return rec.Result()
			},
			wantCode: 1,
			wantErr:  "trigger: dump already in progress (dump_in_progress, status 429). Wait for the running dump to finish, then send the request again.\n",
		},
		{
			name:     "unreadable json",
			answer:   func(*testing.T) *http.Response { return answer(http.StatusServiceUnavailable, "application/json", "{") },
			wantCode: 1,
			wantErr:  "trigger: refused with status 503 and an unreadable error body\n",
		},
		{
			name:     "unreadable run",
			answer:   func(*testing.T) *http.Response { return answer(http.StatusOK, "application/json", "{") },
			wantCode: 1,
			wantErr:  "trigger: answered status 200 with an unreadable body\n",
		},
		{
			name:     "a run with no database",
			answer:   func(*testing.T) *http.Response { return answer(http.StatusOK, "application/json", `{"databases":[]}`) },
			wantCode: 1,
			wantErr:  "trigger: answered status 200 with no database\n",
		},
		{
			name:     "a null run",
			answer:   func(*testing.T) *http.Response { return answer(http.StatusOK, "application/json", "null") },
			wantCode: 1,
			wantErr:  "trigger: answered status 200 with no database\n",
		},
		{
			name: "not json",
			answer: func(*testing.T) *http.Response {
				return answer(http.StatusOK, "text/plain; charset=utf-8", "h/db: ok\n")
			},
			wantCode: 1, wantOut: "h/db: ok\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := tt.answer(t)
			t.Cleanup(func() { _ = resp.Body.Close() })
			var out, errOut bytes.Buffer

			got := reportTrigger(&out, &errOut, resp)

			if got != tt.wantCode {
				t.Errorf("exit code = %d, want %d", got, tt.wantCode)
			}
			if out.String() != tt.wantOut {
				t.Errorf("stdout = %q, want %q", out.String(), tt.wantOut)
			}
			if errOut.String() != tt.wantErr {
				t.Errorf("stderr = %q, want %q", errOut.String(), tt.wantErr)
			}
		})
	}
}

func answer(status int, contentType, body string) *http.Response {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", contentType)
	rec.WriteHeader(status)
	_, _ = rec.WriteString(body)
	return rec.Result()
}

// trigger calls the server's dumps.run row over LISTEN_ADDR, sending
// AUTH_TOKEN as its bearer. With neither AUTH_TOKEN nor AUTH_TOKEN_FILE set it
// sends no token and the server refuses it; with AUTH_TOKEN_FILE unset, an
// empty AUTH_TOKEN stops it before it dials, as a token outside token68 does.
func TestTriggerRunsTheServersDump(t *testing.T) {
	api := triggerAPI(t, goodSpecs)
	for name, tc := range map[string]struct {
		token     string
		unset     bool
		wantCode  int
		wantDials int32 // connections trigger's transport dials
		wantSent  int32 // requests the API receives
		wantOut   string
		wantErr   string
	}{
		"token":                 {token: triggerToken, wantCode: 0, wantDials: 1, wantSent: 1, wantOut: "h1/app: ok (10 bytes)\n"},
		"wrong token":           {token: "other-token", wantCode: 1, wantDials: 1, wantSent: 1, wantErr: "(unauthorized, status 401)"},
		"no token":              {unset: true, wantCode: 1, wantDials: 1, wantSent: 1, wantErr: "(unauthorized, status 401)"},
		"empty token":           {token: "", wantCode: 1, wantDials: 0, wantSent: 0, wantErr: "trigger: invalid configuration: AUTH_TOKEN is set but holds no visible character"},
		"token outside token68": {token: "test token", wantCode: 1, wantDials: 0, wantSent: 0, wantErr: "trigger: invalid configuration: AUTH_TOKEN is refused: not a token68 bearer token"},
	} {
		t.Run(name, func(t *testing.T) {
			// Each case swaps trigger's transport for a clone that counts its
			// dials, and runs its own server in front of the API counting the
			// requests its handler receives, so a refusal before the dial
			// shows as zero of both. Not t.Parallel: localTransport is shared.
			var dials, requests atomic.Int32
			shared := localTransport
			counting := shared.Clone()
			var dialer net.Dialer
			counting.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dials.Add(1)
				return dialer.DialContext(ctx, network, addr)
			}
			localTransport = counting
			t.Cleanup(func() { localTransport = shared })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				api.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			env := map[string]string{"LISTEN_ADDR": srv.Listener.Addr().String()}
			if !tc.unset {
				env["AUTH_TOKEN"] = tc.token
			}
			var out, errOut bytes.Buffer

			got := runTrigger(&out, &errOut, lookupFrom(env))

			if got != tc.wantCode {
				t.Errorf("exit code = %d, want %d (stderr %q)", got, tc.wantCode, errOut.String())
			}
			if out.String() != tc.wantOut {
				t.Errorf("stdout = %q, want %q", out.String(), tc.wantOut)
			}
			if tc.wantErr == "" && errOut.Len() != 0 {
				t.Errorf("stderr = %q, want it empty", errOut.String())
			}
			if !strings.Contains(errOut.String(), tc.wantErr) {
				t.Errorf("stderr = %q, want it to hold %q", errOut.String(), tc.wantErr)
			}
			if got := dials.Load(); got != tc.wantDials {
				t.Errorf("trigger opened %d connections, want %d", got, tc.wantDials)
			}
			if got := requests.Load(); got != tc.wantSent {
				t.Errorf("trigger sent %d requests, want %d", got, tc.wantSent)
			}
		})
	}
}

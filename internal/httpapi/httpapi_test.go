package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/obs"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// stubPG implements dump.PGTool for handler tests. Dump signals entered when
// it can without waiting, then optionally blocks on release, so single-flight
// (429) can be exercised.
type stubPG struct {
	entered   chan struct{}
	release   chan struct{}
	exit      int
	dumpCalls atomic.Int32
}

func (*stubPG) Probe(context.Context, dump.Conn) (int, dump.FailKind, error) {
	return 18, dump.FailNone, nil
}

func (p *stubPG) Dump(_ context.Context, _ dump.Conn, w io.Writer) (int, string, error) {
	p.dumpCalls.Add(1)
	select {
	case p.entered <- struct{}{}:
	default:
	}
	if p.release != nil {
		<-p.release
	}
	_, _ = io.WriteString(w, "PGDMP")
	if p.exit != 0 {
		return p.exit, "boom", nil
	}
	return 0, "", nil
}

func (*stubPG) VerifyTOC(context.Context, *os.File) error { return nil }

type okSignal struct{ ok bool }

func (s okSignal) Healthy() bool { return s.ok }

// readyPage answers /readyz 200; cmd/pg-autodump owns the real check.
var readyPage = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func metricsPage() http.Handler {
	reg, _ := obs.NewRegistry("", nil, &obs.Boot{}, slog.New(slog.DiscardHandler))
	return reg.Handler()
}

// newTestServerInDir puts the cross-process cycle lock in cycleDir, so tests
// can contend on it like an exec'd `pg-autodump run` process would.
func newTestServerInDir(t *testing.T, pg dump.PGTool, token, cycleDir string) *http.Server {
	t.Helper()
	return newTestServerWithCycle(t, pg, token, scheduler.NewExclusive(cycleDir, scheduler.WithLogger(discard())))
}

func newTestServerWithCycle(t *testing.T, pg dump.PGTool, token string, cycle *scheduler.Exclusive) *http.Server {
	t.Helper()
	orch := dump.New(&dump.Params{
		PG:          pg,
		Logger:      discard(),
		DumpDir:     t.TempDir(),
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})
	trigger := NewTrigger(&dump.Guard{}, cycle, orch)
	return mustServer(t, &Deps{
		AllowedHosts: testHosts,
		AuthToken:    masked.NewSecret(token),
		Trigger:      trigger,
		Healthz:      health.CheckHandler(health.Check{Signal: okSignal{ok: true}}),
		Readyz:       readyPage,
		Metrics:      metricsPage(),
		Log:          discard(),
	})
}

// testHosts is the fixtures' ALLOWED_HOSTS: httptest's default Host, so a
// request a test builds is admitted as a listed name.
const testHosts = "example.com"

func mustServer(t *testing.T, d *Deps) *http.Server {
	t.Helper()
	srv, err := NewServer(d)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func newTestServer(t *testing.T, pg dump.PGTool, token string) *http.Server {
	t.Helper()
	return newTestServerInDir(t, pg, token, t.TempDir())
}

// testToken is the AUTH_TOKEN of the test servers, which testBearer carries.
const (
	testToken  = "test-token"
	testBearer = "Bearer " + testToken
)

func post(t *testing.T, srv *http.Server, header string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, DumpRunPath, nil)
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	return rec
}

func TestDumpOKReturns200(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, testToken)
	if rec := post(t, srv, testBearer); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
}

// An operator who pastes a .pgpass row into DB_SPECS gets an invalid entry
// whose raw text holds the password: the response names it <invalid> and
// never echoes the raw text.
func TestDumpBodyNeverEchoesAnInvalidEntry(t *testing.T) {
	const marker = "pw-marker-c41d"
	orch := dump.New(&dump.Params{
		PG:          &stubPG{},
		Logger:      discard(),
		DumpDir:     t.TempDir(),
		Specs:       spec.Parse("h:5432:db:u db.example:5432:app:backup:" + marker),
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})
	srv := mustServer(t, &Deps{
		AllowedHosts: testHosts,
		AuthToken:    masked.NewSecret(testToken),
		Trigger:      NewTrigger(&dump.Guard{}, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch),
		Healthz:      health.CheckHandler(health.Check{Signal: okSignal{ok: true}}),
		Readyz:       readyPage,
		Metrics:      metricsPage(),
		Log:          discard(),
	})
	rec := post(t, srv, testBearer)
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 for a cycle with an invalid entry", rec.Code)
	}
	if strings.Contains(rec.Body.String(), marker) {
		t.Error("dumps.run answer carries the pasted password marker")
	}
	f := requireDumpFailed(t, rec)
	want := []FailedDatabase{{Host: dump.InvalidEntry, Database: dump.InvalidEntry, Outcome: "invalid"}}
	if f.Total != 2 || f.Failed != 1 || !slices.Equal(f.Failures, want) {
		t.Errorf("dump_failed detail = %+v, want 2 databases, 1 failed, failures %+v", f, want)
	}
}

func TestDumpFailureReturns500(t *testing.T) {
	srv := newTestServer(t, &stubPG{exit: 1}, testToken)
	if rec := post(t, srv, testBearer); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

// The response body carries only the reason word, never raw pg_dump stderr
// (which can echo schema/object/role names); stderr goes to logs only.
func TestDumpFailureBodyOmitsStderr(t *testing.T) {
	srv := newTestServer(t, &stubPG{exit: 1}, testToken)
	rec := post(t, srv, testBearer)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, "boom") {
		t.Errorf("body = %q leaked pg_dump stderr 'boom'; it must be logs-only", body)
	}
	f := requireDumpFailed(t, rec)
	if want := []FailedDatabase{{Host: "h", Database: "db", Outcome: "pg_error"}}; !slices.Equal(f.Failures, want) {
		t.Errorf("failures = %+v, want %+v", f.Failures, want)
	}
}

func TestAuthRequired(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, "sekret")
	rejected := map[string]string{
		"missing token":          "",
		"non-bearer scheme":      "Basic sekret",
		"empty presented token":  "Bearer ",
		"prefix-matching token":  "Bearer sekret-with-suffix",
		"wrong token":            "Bearer wrong",
		"no space after scheme":  "Bearersekret",
		"bearer-prefixed scheme": "Bearerx sekret",
		"only spaces after it":   "Bearer   ",
		"tab after the scheme":   "Bearer\tsekret",
		"token then a space":     "Bearer sekret ",
	}
	// Each refusal gets its own server, so the failed-attempt throttle, which
	// answers 429 once a server's budget is spent, never hides the 401 under
	// test.
	for name, header := range rejected {
		t.Run(name, func(t *testing.T) {
			if rec := post(t, newTestServer(t, &stubPG{}, "sekret"), header); rec.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", rec.Code)
			}
		})
	}
	t.Run("rejection is the unauthorized envelope with a Bearer challenge", func(t *testing.T) {
		rec := post(t, srv, "Bearer wrong")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
		if got := rec.Result().Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want %q (RFC 9110 section 11.6.1)", got, "Bearer")
		}
		var body httpserver.ErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != "unauthorized" || body.RequestID == "" {
			t.Errorf("401 body = %q, want the unauthorized envelope with a request id", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "sekret") {
			t.Errorf("401 body %q echoes the configured token", rec.Body.String())
		}
	})
	// RFC 9110 section 11.1: the scheme is case-insensitive. RFC 6750
	// section 2.1: one or more spaces follow it.
	for _, header := range []string{"Bearer sekret", "bearer sekret", "BEARER sekret", "Bearer  sekret"} {
		t.Run("correct token accepted as "+header, func(t *testing.T) {
			if rec := post(t, srv, header); rec.Code != http.StatusOK {
				t.Errorf("correct token rejected: status = %d", rec.Code)
			}
		})
	}
	t.Run("two Authorization lines refused", func(t *testing.T) {
		if rec := postLines(t, srv, "Bearer sekret", "Bearer sekret"); rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})
	// A credential outside token68 is refused even when it equals the
	// configured token: only the reader's format check refuses it.
	t.Run("token outside token68 refused even when it matches", func(t *testing.T) {
		if rec := post(t, newTestServer(t, &stubPG{}, "sek!ret"), "Bearer sek!ret"); rec.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", rec.Code)
		}
	})
	// token68 allows trailing = padding, which the reader passes on whole.
	t.Run("padded token accepted", func(t *testing.T) {
		padded := newTestServer(t, &stubPG{}, "c2VrcmV0==")
		if rec := post(t, padded, "Bearer c2VrcmV0=="); rec.Code != http.StatusOK {
			t.Errorf("padded token rejected: status = %d", rec.Code)
		}
	})
}

// postLines posts to dumps.run with one Authorization line per header.
func postLines(t *testing.T, srv *http.Server, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, DumpRunPath, nil)
	for _, h := range headers {
		req.Header.Add("Authorization", h)
	}
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	return rec
}

// With no token configured dumps.run admits nothing: every request that
// reaches the token check is the unauthorized envelope with a Bearer challenge
// and runs no dump, whatever it presents.
func TestNoTokenRefusesEveryRequest(t *testing.T) {
	for name, header := range map[string]string{
		"no header":         "",
		"empty bearer":      "Bearer ",
		"bearer":            "Bearer anything",
		"the test token":    testBearer,
		"non-bearer scheme": "Basic anything",
	} {
		t.Run(name, func(t *testing.T) {
			pg := &stubPG{}
			srv := newTestServer(t, pg, "")
			rec := post(t, srv, header)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (body %s)", rec.Code, rec.Body.String())
			}
			requireRefusal(t, rec, "unauthorized")
			if got := rec.Result().Header.Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want %q", got, "Bearer")
			}
			if got := pg.dumpCalls.Load(); got != 0 {
				t.Errorf("Dump calls = %d, want 0", got)
			}
		})
	}
}

func TestNonPostReturns405(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, testToken)
	req := httptest.NewRequest(http.MethodGet, DumpRunPath, nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET %s status = %d, want 405", DumpRunPath, rec.Code)
	}
	if got := rec.Result().Header.Get("Allow"); got != http.MethodPost {
		t.Errorf("Allow = %q, want POST", got)
	}
	requireRefusal(t, rec, "method_not_allowed")
}

func TestSingleFlightReturns429(t *testing.T) {
	pg := blockingPG()
	srv := newTestServer(t, pg, testToken)
	first := postInFlight(t, srv, pg)

	rec := postWithin(t, srv)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrent dump: status = %d, want 429", rec.Code)
	}
	requireRefusal(t, rec, "dump_in_progress")
	requireOneMinuteWait(t, rec)

	if rec := first(); rec.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", rec.Code)
	}
}

// blockingPG is a stubPG whose every Dump waits for release.
func blockingPG() *stubPG {
	return &stubPG{entered: make(chan struct{}, 1), release: make(chan struct{})}
}

// waitBound bounds every wait of the contention tests, so a regression fails
// them instead of hanging the package.
const waitBound = 10 * time.Second

// postInFlight starts a dumps.run request on srv and returns once its dump is
// inside pg's Dump, failing if the request answers first. answer releases
// every dump and returns the response; cleanup calls it too, so a failed
// assertion never strands the request or the cycle lock it holds.
func postInFlight(t *testing.T, srv *http.Server, pg *stubPG) (answer func() *httptest.ResponseRecorder) {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- post(t, srv, testBearer) }()
	var release sync.Once
	var rec *httptest.ResponseRecorder
	answer = func() *httptest.ResponseRecorder {
		release.Do(func() { close(pg.release) })
		if rec == nil {
			select {
			case rec = <-done:
			case <-time.After(waitBound):
				t.Fatalf("the first request did not answer within %s of its release", waitBound)
			}
		}
		return rec
	}
	t.Cleanup(func() { answer() })
	select {
	case <-pg.entered:
	case rec = <-done:
		t.Fatalf("the first request answered %d before its dump started (body %s)", rec.Code, rec.Body.String())
	case <-time.After(waitBound):
		t.Fatalf("the first request's dump did not start within %s", waitBound)
	}
	return answer
}

// postWithin posts to dumps.run, failing the test when no answer comes within
// waitBound, so a request that waits on another never hangs it.
func postWithin(t *testing.T, srv *http.Server) *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- post(t, srv, testBearer) }()
	select {
	case rec := <-done:
		return rec
	case <-time.After(waitBound):
		t.Fatalf("dumps.run gave no answer within %s", waitBound)
		return nil
	}
}

func TestHealthz(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, testToken)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}
}

// A malformed entry is answered by the fixed invalid-entry identity and its
// one-based position, never by a field parsed before its refusal.
func TestDumpBodyNeverEchoesAnEarlierField(t *testing.T) {
	const canary = "pgadcanary"
	orch := dump.New(&dump.Params{
		PG:          &stubPG{},
		Logger:      discard(),
		DumpDir:     t.TempDir(),
		Specs:       spec.Parse("h:5432:db:u " + canary + ":notaport:db:u h:5432:" + canary + ":-u"),
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})
	srv := mustServer(t, &Deps{
		AllowedHosts: testHosts,
		AuthToken:    masked.NewSecret(testToken),
		Trigger:      NewTrigger(&dump.Guard{}, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch),
		Healthz:      health.CheckHandler(health.Check{Signal: okSignal{ok: true}}),
		Readyz:       readyPage,
		Metrics:      metricsPage(),
		Log:          discard(),
	})
	rec := post(t, srv, testBearer)
	if strings.Contains(rec.Body.String(), canary) {
		t.Errorf("dumps.run answer = %q carries a malformed entry's field", rec.Body.String())
	}
	f := requireDumpFailed(t, rec)
	invalid := FailedDatabase{Host: dump.InvalidEntry, Database: dump.InvalidEntry, Outcome: "invalid"}
	if want := []FailedDatabase{invalid, invalid}; f.Total != 3 || f.Failed != 2 || !slices.Equal(f.Failures, want) {
		t.Errorf("dump_failed detail = %+v, want 3 databases, 2 failed, failures %+v", f, want)
	}
}

// GET /metrics answers a scraper that carries no bearer, as /healthz does,
// even when AUTH_TOKEN guards dumps.run.
func TestMetricsNeedsNoBearer(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, "s3cret")
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics with AUTH_TOKEN set and no bearer: status = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "pg_autodump_last_cycle_ok") {
		t.Errorf("GET /metrics body lacks pg_autodump_last_cycle_ok:\n%s", body)
	}
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "pg_autodump_last_cycle_ok") {
		t.Errorf("POST /metrics: status = %d, want the API's 404 and no metrics", rec.Code)
	}
}

// newHealthTestServer wires the orchestrator's health sink and /healthz onto
// one health Status, as runServer does.
func newHealthTestServer(t *testing.T, pg dump.PGTool) (*http.Server, *health.Status) {
	t.Helper()
	st := health.NewStatus(health.WithLogger(slog.New(slog.DiscardHandler)))
	orch := dump.New(&dump.Params{
		PG:          pg,
		Logger:      discard(),
		Health:      st,
		DumpDir:     t.TempDir(),
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})
	trigger := NewTrigger(&dump.Guard{}, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch)
	return mustServer(t, &Deps{AllowedHosts: testHosts, AuthToken: masked.NewSecret(testToken), Trigger: trigger, Healthz: health.CheckHandler(health.Check{Signal: st}), Readyz: readyPage, Metrics: metricsPage(), Log: discard()}), st
}

func healthz(t *testing.T, srv *http.Server) int {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	return rec.Code
}

// A dump run over zero configured databases dumped nothing: 500, a body that
// says so, and the verdict unhealthy, so an empty DB_SPECS cannot read as a
// successful cycle.
func TestDumpNoDatabasesReturns500(t *testing.T) {
	st := health.NewStatus(health.WithLogger(slog.New(slog.DiscardHandler)))
	orch := dump.New(&dump.Params{
		PG:          &stubPG{},
		Logger:      discard(),
		Health:      st,
		DumpDir:     t.TempDir(),
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})
	trigger := NewTrigger(&dump.Guard{}, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch)
	srv := mustServer(t, &Deps{AllowedHosts: testHosts, AuthToken: masked.NewSecret(testToken), Trigger: trigger, Healthz: health.CheckHandler(health.Check{Signal: st}), Readyz: readyPage, Metrics: metricsPage(), Log: discard()})
	st.Set(true)

	rec := post(t, srv, testBearer)
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("dump run with no databases: status = %d, want 500", rec.Code)
	}
	requireRefusal(t, rec, "no_databases_configured")
	if st.Healthy() {
		t.Error("verdict healthy after a cycle over zero databases; want it unhealthy")
	}
}

// A dump run whose cycle has a failed database answers 500 AND marks the
// container unhealthy: the healthy verdict the boot left is replaced and
// /healthz turns 503.
func TestDumpFailureMarksUnhealthy(t *testing.T) {
	srv, st := newHealthTestServer(t, &stubPG{exit: 1})
	st.Set(true)

	if rec := post(t, srv, testBearer); rec.Code != http.StatusInternalServerError {
		t.Fatalf("dump run status = %d, want 500", rec.Code)
	}
	if st.Healthy() {
		t.Error("verdict healthy after a failed cycle; want it unhealthy")
	}
	if got := healthz(t, srv); got != http.StatusServiceUnavailable {
		t.Errorf("/healthz after a failed cycle = %d, want 503", got)
	}
}

// Health follows the most recent cycle: a fully successful dump run after a
// failed one restores the healthy verdict without a restart.
func TestDumpSuccessAfterFailureRestoresHealth(t *testing.T) {
	pg := &stubPG{exit: 1}
	srv, st := newHealthTestServer(t, pg)
	if rec := post(t, srv, testBearer); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failing dump run status = %d, want 500", rec.Code)
	}
	if st.Healthy() {
		t.Fatal("verdict healthy after the failed cycle; the recovery test needs an unhealthy start")
	}

	pg.exit = 0
	if rec := post(t, srv, testBearer); rec.Code != http.StatusOK {
		t.Fatalf("recovering dump run status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if !st.Healthy() {
		t.Error("verdict unhealthy after a fully successful cycle; want it healthy")
	}
	if got := healthz(t, srv); got != http.StatusOK {
		t.Errorf("/healthz after the recovering cycle = %d, want 200", got)
	}
}

// newTestServerWithLog mirrors newTestServerWithCycle but routes the
// server's logger to a caller-owned buffer.
func newTestServerWithLog(t *testing.T, pg dump.PGTool, buf *bytes.Buffer, cycle *scheduler.Exclusive) *http.Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(buf, nil))
	orch := dump.New(&dump.Params{
		PG:          pg,
		Logger:      discard(),
		DumpDir:     t.TempDir(),
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
	})
	trigger := NewTrigger(&dump.Guard{}, cycle, orch)
	return mustServer(t, &Deps{
		AllowedHosts: testHosts,
		AuthToken:    masked.NewSecret(testToken),
		Trigger:      trigger,
		Healthz:      health.CheckHandler(health.Check{Signal: okSignal{ok: true}}),
		Readyz:       readyPage,
		Metrics:      metricsPage(),
		Log:          logger,
	})
}

// A full success answers every database's outcome, its detail line and the
// dump's size.
func TestDumpOKAnswersEachDatabase(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, testToken)
	rec := post(t, srv, testBearer)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	requireJSON(t, rec)
	want := DatabaseResult{Host: "h", Database: "db", Outcome: "ok", Detail: "ok (5 bytes)", Port: 5432, Bytes: 5}
	if got := decodeRun(t, rec); !slices.Equal(got.Databases, DatabaseResults{want}) {
		t.Errorf("databases = %+v, want [%+v]", got.Databases, want)
	}
}

// A cycle-lock failure is logged through the logger supplied to NewServer,
// not the default.
func TestServerUsesSuppliedLogger(t *testing.T) {
	var buf bytes.Buffer
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := newTestServerWithLog(t, &stubPG{}, &buf, scheduler.NewExclusive(file, scheduler.WithLogger(discard())))

	if rec := post(t, srv, testBearer); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(buf.String(), "cycle coordination failed") {
		t.Errorf("supplied logger got %q, want the cycle coordination failure", buf.String())
	}
}

// A held cycle lock, as an exec'd `pg-autodump run` holds it, makes
// dumps.run answer dump_in_progress with its one-minute wait, same as
// in-process contention. The test takes the lock itself.
func TestHeldCycleLockReturns429(t *testing.T) {
	cycleDir := t.TempDir()
	srv := newTestServerInDir(t, &stubPG{}, testToken, cycleDir)
	lock, ok, err := scheduler.TryLock(filepath.Join(cycleDir, scheduler.ExclusiveLockName))
	if err != nil || !ok {
		t.Fatalf("TryLock(cycle.lock) = ok=%v err=%v, want held", ok, err)
	}
	defer lock.Unlock()

	rec := post(t, srv, testBearer)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("dump with the cycle lock held: status = %d, want 429", rec.Code)
	}
	requireRefusal(t, rec, "dump_in_progress")
	requireOneMinuteWait(t, rec)
}

// requireLimiterWait requires rec to carry its limiter's own wait, not a
// code's default: one Retry-After of 1 to most seconds, the body's
// retry_after_ms rounded up.
func requireLimiterWait(t *testing.T, rec *httptest.ResponseRecorder, most int) {
	t.Helper()
	vs := rec.Result().Header.Values("Retry-After")
	if len(vs) != 1 {
		t.Fatalf("Retry-After = %q, want one value", vs)
	}
	secs, err := strconv.Atoi(vs[0])
	if err != nil || secs < 1 || secs > most {
		t.Fatalf("Retry-After = %q, want 1 to %d seconds", vs[0], most)
	}
	var body struct {
		RetryAfterMS int64 `json:"retry_after_ms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("refusal body %q: %v", rec.Body.String(), err)
	}
	if ms := body.RetryAfterMS; ms <= int64(secs-1)*1000 || ms > int64(secs)*1000 {
		t.Errorf("retry_after_ms = %d, want it to round up to Retry-After's %d s", ms, secs)
	}
}

// requireOneMinuteWait requires rec to carry dump_in_progress's default
// wait, one minute, as Retry-After and retry_after_ms.
func requireOneMinuteWait(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Result().Header.Values("Retry-After"); !slices.Equal(got, []string{"60"}) {
		t.Errorf("Retry-After = %q, want one value of 60", got)
	}
	var body struct {
		RetryAfterMS int64 `json:"retry_after_ms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("refusal body %q: %v", rec.Body.String(), err)
	}
	if body.RetryAfterMS != 60000 {
		t.Errorf("retry_after_ms = %d, want 60000", body.RetryAfterMS)
	}
}

// A dump run whose start the closed shutdown gate refused ran nothing because
// the server is stopping: 503, not the 429 that says another run holds the
// cycle.
func TestDumpDuringShutdownReturns503(t *testing.T) {
	pg := &stubPG{}
	shutdown, cancel := context.WithCancel(t.Context())
	cancel()
	gated := scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard()), scheduler.WithGate(shutdown.Done()))
	srv := newTestServerWithCycle(t, pg, testToken, gated)

	rec := post(t, srv, testBearer)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("dump run after shutdown began: status = %d, want 503", rec.Code)
	}
	requireRefusal(t, rec, "shutting_down")
	if got := pg.dumpCalls.Load(); got != 0 {
		t.Errorf("Dump calls = %d, want 0 (the gate refuses the run)", got)
	}
}

// Trigger.Run reports why nothing ran: a closed shutdown gate is OutcomeGated,
// a run already in flight in this process or another is OutcomeSkipped.
func TestTriggerRunReportsWhyNothingRan(t *testing.T) {
	newTrigger := func(t *testing.T, pg dump.PGTool, cycle *scheduler.Exclusive) *Trigger {
		t.Helper()
		orch := dump.New(&dump.Params{
			PG:          pg,
			Logger:      discard(),
			DumpDir:     t.TempDir(),
			Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
			DumpTimeout: 30 * time.Second,
			Concurrency: 1,
		})
		return NewTrigger(&dump.Guard{}, cycle, orch)
	}
	check := func(t *testing.T, results []dump.Result, outcome scheduler.Outcome, err error, want scheduler.Outcome) {
		t.Helper()
		if outcome != want || err != nil {
			t.Errorf("Trigger.Run() = (%v, %v), want (%v, nil)", outcome, err, want)
		}
		if results != nil {
			t.Errorf("Trigger.Run() results = %+v, want nil (nothing ran)", results)
		}
	}

	t.Run("shutdown gate closed", func(t *testing.T) {
		shutdown, cancel := context.WithCancel(t.Context())
		cancel()
		gated := scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard()), scheduler.WithGate(shutdown.Done()))
		results, outcome, err := newTrigger(t, &stubPG{}, gated).Run()
		check(t, results, outcome, err, scheduler.OutcomeGated)
	})
	t.Run("cycle lock held by another process", func(t *testing.T) {
		cycleDir := t.TempDir()
		lock, ok, err := scheduler.TryLock(filepath.Join(cycleDir, scheduler.ExclusiveLockName))
		if err != nil || !ok {
			t.Fatalf("TryLock(cycle.lock) = ok=%v err=%v, want held", ok, err)
		}
		defer lock.Unlock()
		results, outcome, err := newTrigger(t, &stubPG{}, scheduler.NewExclusive(cycleDir, scheduler.WithLogger(discard()))).Run()
		check(t, results, outcome, err, scheduler.OutcomeSkipped)
	})
	t.Run("guard held in this process", func(t *testing.T) {
		guard := &dump.Guard{}
		release, ok := guard.TryAcquire(func() {})
		if !ok {
			t.Fatal("a fresh dump guard refused its first run")
		}
		defer release()
		pg := &stubPG{}
		orch := dump.New(&dump.Params{
			PG: pg, Logger: discard(), DumpDir: t.TempDir(), DumpTimeout: 30 * time.Second, Concurrency: 1,
			Specs: []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
		})
		tr := NewTrigger(guard, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch)

		results, outcome, err := tr.Run()
		check(t, results, outcome, err, scheduler.OutcomeSkipped)
		if got := pg.dumpCalls.Load(); got != 0 {
			t.Errorf("Dump calls = %d, want 0 (the guard refuses the run)", got)
		}
	})
}

// Rerun demand queued while the server's cycle is in flight is executed by
// the server before the HTTP response is written; the requester never blocks
// and the handler body reports only the caller's own first run.
func TestQueuedRunDemandConsumedByServerCycle(t *testing.T) {
	cycleDir := t.TempDir()
	pg := blockingPG()
	srv := newTestServerInDir(t, pg, testToken, cycleDir)
	first := postInFlight(t, srv, pg)

	requester := scheduler.NewExclusive(cycleDir, scheduler.WithLogger(discard()))
	queued := make(chan error, 1)
	go func() {
		outcome, err := requester.Run(func() error {
			t.Error("requester executed the job; want it queued behind the in-flight cycle")
			return nil
		})
		if err == nil && outcome != scheduler.OutcomeQueued {
			err = fmt.Errorf("outcome %v, want queued", outcome)
		}
		queued <- err
	}()
	select {
	case err := <-queued:
		if err != nil {
			t.Fatalf("requester.Run: %v", err)
		}
	case <-time.After(waitBound):
		t.Fatalf("requester.Run did not return within %s behind the in-flight cycle", waitBound)
	}

	rec := first()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := decodeRun(t, rec); len(got.Databases) != 1 {
		t.Errorf("databases = %+v, want the caller's own single-run report", got.Databases)
	}
	if got := pg.dumpCalls.Load(); got != 2 {
		t.Fatalf("Dump calls = %d, want 2 (own cycle + one coalesced rerun)", got)
	}
}

// NewServer's timeout budget: IdleTimeout 60s, ReadHeaderTimeout/ReadTimeout
// 10s, no WriteTimeout (a dump run holds the response open for minutes).
func TestServerTimeoutsConfigured(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, testToken)
	if srv.IdleTimeout != 60*time.Second {
		t.Errorf("IdleTimeout = %v, want 60s", srv.IdleTimeout)
	}
	if srv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("ReadHeaderTimeout = %v, want 10s (the slow-header guard)", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != srv.ReadHeaderTimeout {
		t.Errorf("ReadTimeout = %v, want the same budget as ReadHeaderTimeout (%v)",
			srv.ReadTimeout, srv.ReadHeaderTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want 0 (a dump run holds the response open by design)", srv.WriteTimeout)
	}
}

// httpserver's baseline hardening headers are present, but no CSP or HSTS: this
// is a plain-HTTP, non-browser control endpoint, and HSTS would make a
// browser refuse plain HTTP to the host.
func TestSecurityHeadersPresent(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, testToken)
	rec := post(t, srv, testBearer)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Result().Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Result().Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if got := rec.Result().Header.Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
		t.Errorf("Referrer-Policy = %q, want strict-origin-when-cross-origin", got)
	}
	if got := rec.Result().Header.Get("Content-Security-Policy"); got != "" {
		t.Errorf("Content-Security-Policy = %q, want unset (non-browser endpoint)", got)
	}
	if got := rec.Result().Header.Get("Strict-Transport-Security"); got != "" {
		t.Errorf("Strict-Transport-Security = %q, want unset (plain-HTTP endpoint)", got)
	}
}

// throttleProbeAttempts must exceed both limits on failed requests.
const throttleProbeAttempts = 64

// untilThrottled sends the same request until it is throttled and answers how
// many were admitted to their 401s, and the 429.
func untilThrottled(t *testing.T, srv *http.Server, header string) (admitted int, throttled *httptest.ResponseRecorder) {
	t.Helper()
	for range throttleProbeAttempts {
		rec := post(t, srv, header)
		if rec.Code == http.StatusTooManyRequests {
			return admitted, rec
		}
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401 or 429", admitted+1, rec.Code)
		}
		admitted++
	}
	t.Fatalf("%d attempts with Authorization %q were never throttled", throttleProbeAttempts, header)
	return admitted, nil
}

// postFrom posts a dump run from the client address addr.
func postFrom(srv *http.Server, addr, header string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, DumpRunPath, nil)
	req.RemoteAddr = addr
	req.Header.Set("Authorization", header)
	srv.Handler.ServeHTTP(rec, req)
	return rec
}

// A client gets its ten wrong tokens a minute, then waits whatever it sends:
// the right token gets the same answer as a wrong one. Another client's token
// is admitted meanwhile, and so are the routes that check no token.
func TestAuthFailureThrottle(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, "sekrit")

	admitted, throttled := untilThrottled(t, srv, "Bearer wrong")
	if admitted != 10 {
		t.Errorf("wrong tokens admitted to their 401s = %d, want 10", admitted)
	}
	requireLimiterWait(t, throttled, 60)
	body := requireRefusal(t, throttled, "too_many_auth_failures")
	requireWireVersion(t, throttled, apiVersion)
	requireThrottleRemediation(t, body.Remediation)

	held := post(t, srv, "Bearer sekrit")
	requireLimiterWait(t, held, 60)
	if got := requireRefusal(t, held, "too_many_auth_failures"); got.Message != body.Message || held.Code != throttled.Code {
		t.Errorf("the right token while held = %d %q, want what a wrong one gets, %d %q", held.Code, got.Message, throttled.Code, body.Message)
	}
	if rec := post(t, srv, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("a request without a token while its client is held: status = %d, want 401 from a limit of its own", rec.Code)
	}
	if rec := postFrom(srv, "198.51.100.7:4000", "Bearer sekrit"); rec.Code != http.StatusOK {
		t.Errorf("another client's right token: status = %d, want 200", rec.Code)
	}

	rec := httptest.NewRecorder()

	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, DumpRunPath, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET %s with empty bucket: status = %d, want 405", DumpRunPath, rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz with empty bucket: status = %d, want 200", rec.Code)
	}
}

// requireThrottleRemediation requires the failed-token throttle's remediation
// to give both instructions: how to send the token, and what to do with no
// token set.
func requireThrottleRemediation(t *testing.T, remediation string) {
	t.Helper()
	for _, want := range []string{
		"send the token AUTH_TOKEN or AUTH_TOKEN_FILE sets as Authorization: Bearer <token>",
		"With neither set, set one on pg-autodump and restart it first.",
	} {
		if !strings.Contains(remediation, want) {
			t.Errorf("throttled remediation = %q, want it to contain %q", remediation, want)
		}
	}
}

// Requests that present no token are throttled among themselves and hold back
// no token, whoever sends them.
func TestAuthFailureThrottle_nonePresented(t *testing.T) {
	for name, header := range map[string]string{"no header": "", "another scheme": "Basic sentinel"} {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t, &stubPG{}, "sekrit")
			admitted, throttled := untilThrottled(t, srv, header)
			if admitted != 10 {
				t.Errorf("requests without a token admitted to their 401s = %d, want 10", admitted)
			}
			requireLimiterWait(t, throttled, 6)
			requireWireVersion(t, throttled, apiVersion)
			body := requireRefusal(t, throttled, "too_many_auth_failures")
			if !strings.HasPrefix(body.Message, "too many requests without a bearer token") {
				t.Errorf("throttled message = %q, want it to name the missing token", body.Message)
			}
			for _, valid := range []string{"Bearer sekrit", "bearer sekrit", "Bearer  sekrit"} {
				if rec := post(t, srv, valid); rec.Code != http.StatusOK {
					t.Errorf("valid %q meanwhile: status = %d, want 200", valid, rec.Code)
				}
			}
			if rec := postLines(t, srv, "Bearer sekrit", "Bearer sekrit"); rec.Code != http.StatusTooManyRequests {
				t.Errorf("two Authorization lines meanwhile: status = %d, want 429, since neither is read", rec.Code)
			}
			if rec := postFrom(srv, "198.51.100.7:4000", header); rec.Code != http.StatusTooManyRequests {
				t.Errorf("another client without a token meanwhile: status = %d, want 429 from the count they share", rec.Code)
			}
		})
	}
}

// A web page that reaches the port under a name of its own sends wrong tokens
// from its visitor's address. They hold back no token of that visitor.
func TestAuthFailureThrottle_foreignHost(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, "sekrit")
	throttled := 0
	for range throttleProbeAttempts {
		req := httptest.NewRequest(http.MethodPost, DumpRunPath, nil)
		req.Host = "rebind.example:9472"
		req.Header.Set("Authorization", "Bearer wrong")
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		switch rec.Code {
		case http.StatusForbidden:
		case http.StatusTooManyRequests:
			throttled++
		default:
			t.Fatalf("wrong token under a foreign Host: status = %d, want 403 or 429", rec.Code)
		}
	}
	if throttled != throttleProbeAttempts-10 {
		t.Errorf("throttled = %d of %d, want all but the first 10", throttled, throttleProbeAttempts)
	}
	if rec := post(t, srv, ""); rec.Code != http.StatusTooManyRequests {
		t.Errorf("a request without a token meanwhile: status = %d, want 429 from the count they share", rec.Code)
	}
	if rec := post(t, srv, "Bearer sekrit"); rec.Code != http.StatusOK {
		t.Errorf("the right token from the same address: status = %d, want 200", rec.Code)
	}
}

// A client is admitted again once its oldest wrong token is a minute old, and
// one request without a token every six seconds.
func TestAuthFailureThrottle_waits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := newTestServer(t, &stubPG{}, "sekrit")
		untilThrottled(t, srv, "Bearer wrong")
		untilThrottled(t, srv, "")
		time.Sleep(6 * time.Second)
		for i, want := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
			if rec := post(t, srv, ""); rec.Code != want {
				t.Errorf("request %d without a token after 6 s: status = %d, want %d", i+1, rec.Code, want)
			}
		}
		time.Sleep(53 * time.Second)
		if rec := post(t, srv, "Bearer sekrit"); rec.Code != http.StatusTooManyRequests {
			t.Errorf("the right token after 59 s: status = %d, want 429", rec.Code)
		}
		time.Sleep(time.Second)
		if rec := post(t, srv, "Bearer sekrit"); rec.Code != http.StatusOK {
			t.Errorf("the right token after a minute: status = %d, want 200", rec.Code)
		}
	})
}

// Public IPv6 addresses of one /64 count as one client.
func TestAuthFailureThrottle_IPv6Network(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, "sekrit")
	for range 10 {
		postFrom(srv, "[2a00:1450:4007:80e::1]:4000", "Bearer wrong")
	}
	if rec := postFrom(srv, "[2a00:1450:4007:80e::2]:4000", "Bearer sekrit"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("the right token from the same /64: status = %d, want 429", rec.Code)
	}
	if rec := postFrom(srv, "[2a00:1450:4007:80f::1]:4000", "Bearer sekrit"); rec.Code != http.StatusOK {
		t.Errorf("the right token from the next /64: status = %d, want 200", rec.Code)
	}
}

func TestAuthFailureThrottle_noneConfigured(t *testing.T) {
	pg := &stubPG{}
	srv := newTestServer(t, pg, "")
	admitted, throttled := untilThrottled(t, srv, testBearer)
	if admitted != 10 {
		t.Errorf("requests admitted to their 401s = %d, want 10", admitted)
	}
	body := requireRefusal(t, throttled, "too_many_auth_failures")
	requireWireVersion(t, throttled, apiVersion)
	if !strings.Contains(body.Message, "no AUTH_TOKEN is configured") {
		t.Errorf("throttled message = %q, want it to name the missing AUTH_TOKEN", body.Message)
	}
	requireThrottleRemediation(t, body.Remediation)
	requireLimiterWait(t, throttled, 6)
	if got := pg.dumpCalls.Load(); got != 0 {
		t.Errorf("Dump calls = %d, want 0", got)
	}
}

// A token past its documented burst of 10 requests is refused rate_limited
// with its limiter's own wait, before any dump runs.
func TestTokenOverItsRateIsRateLimited(t *testing.T) {
	const burst = 10
	pg := &stubPG{}
	srv := newTestServer(t, pg, testToken)
	for i := range burst {
		if rec := post(t, srv, testBearer); rec.Code != http.StatusOK {
			t.Fatalf("request %d inside the burst: status = %d, want 200 (body %s)", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := post(t, srv, testBearer)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request past the burst: status = %d, want 429 (body %s)", rec.Code, rec.Body.String())
	}
	requireRefusal(t, rec, "rate_limited")
	requireLimiterWait(t, rec, 6)
	if got := pg.dumpCalls.Load(); got != burst {
		t.Errorf("Dump calls = %d, want %d", got, burst)
	}
}

// ALLOWED_HOSTS covers every route of the one listener: a Host outside the
// list never reaches the API, /healthz, /readyz or /metrics, while a
// loopback request with a loopback Host passes.
func TestHostAllowlistCoversEveryRoute(t *testing.T) {
	srv := newHostTestServer(t)
	cases := []struct {
		method, path, host, remote string
		want                       int
	}{
		{http.MethodGet, "/healthz", "pg-autodump:9472", "192.0.2.7:4000", http.StatusOK},
		{http.MethodGet, "/metrics", "pg-autodump", "192.0.2.7:4000", http.StatusOK},
		{http.MethodGet, "/healthz", "attacker.example", "192.0.2.7:4000", http.StatusForbidden},
		{http.MethodGet, "/readyz", "pg-autodump", "192.0.2.7:4000", http.StatusOK},
		{http.MethodGet, "/metrics", "attacker.example", "192.0.2.7:4000", http.StatusForbidden},
		{http.MethodGet, "/readyz", "attacker.example", "192.0.2.7:4000", http.StatusForbidden},
		{http.MethodPost, DumpRunPath, "attacker.example", "192.0.2.7:4000", http.StatusForbidden},
		{http.MethodGet, "/api/openapi.json", "attacker.example", "192.0.2.7:4000", http.StatusForbidden},
		{http.MethodGet, "/api/reference", "attacker.example", "192.0.2.7:4000", http.StatusForbidden},
		{http.MethodGet, "/.well-known/api-catalog", "attacker.example", "192.0.2.7:4000", http.StatusForbidden},
		{http.MethodGet, "/api/openapi.json", "pg-autodump", "192.0.2.7:4000", http.StatusOK},
		{http.MethodGet, "/healthz", "127.0.0.1:9472", "127.0.0.1:4000", http.StatusOK},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host, req.RemoteAddr = tc.host, tc.remote
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s as Host %q from %s = %d, want %d", tc.method, tc.path, tc.host, tc.remote, rec.Code, tc.want)
		}
	}
}

// A refused Host gets the envelope whose remediation names ALLOWED_HOSTS.
func TestHostRefusalNamesTheSetting(t *testing.T) {
	srv := newHostTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "attacker.example"
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	requireRefusal(t, rec, "host_not_allowed")
	var body httpserver.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.Remediation, "ALLOWED_HOSTS") {
		t.Errorf("remediation = %q, want it to name ALLOWED_HOSTS", body.Remediation)
	}
}

func TestNonCanonicalPathRefused(t *testing.T) {
	srv := newHostTestServer(t)
	cases := []struct {
		method, path, host string
		want               int
		code               errcode.Code
	}{
		{http.MethodPost, "/api//dumps/run", "pg-autodump", http.StatusBadRequest, "non_canonical_path"},
		{http.MethodPost, "/api/dumps/%2E%2E/dumps/run", "pg-autodump", http.StatusBadRequest, "non_canonical_path"},
		{http.MethodPost, "//api/dumps/run", "pg-autodump", http.StatusBadRequest, "non_canonical_path"},
		{http.MethodGet, "/metrics/../healthz", "pg-autodump", http.StatusBadRequest, "non_canonical_path"},
		{http.MethodGet, "/./healthz", "pg-autodump", http.StatusBadRequest, "non_canonical_path"},
		{http.MethodGet, "/%2e%2e/healthz", "pg-autodump", http.StatusBadRequest, "non_canonical_path"},
		{http.MethodPost, "/api/dumps%2Frun", "pg-autodump", http.StatusBadRequest, "non_canonical_path"},
		{http.MethodGet, "/healthz|", "pg-autodump", http.StatusBadRequest, "non_canonical_path"},
		{http.MethodGet, "/metrics/../healthz", "attacker.example", http.StatusForbidden, "host_not_allowed"},
		{http.MethodGet, "/nope", "pg-autodump", http.StatusNotFound, ""},
		{http.MethodGet, "/healthz/", "pg-autodump", http.StatusNotFound, ""},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host = tc.host
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s as Host %q = %d, want %d", tc.method, tc.path, tc.host, rec.Code, tc.want)
			continue
		}
		if tc.code == "" {
			if strings.Contains(rec.Body.String(), "non_canonical_path") {
				t.Errorf("%s %s body = %q, want no non_canonical_path", tc.method, tc.path, rec.Body.String())
			}
			continue
		}
		requireRefusal(t, rec, tc.code)
	}
}

// apiVersion is the API's first version, the Wire-Version every answer of a
// path the API claims carries.
const apiVersion = "1.0"

// requireWireVersion requires rec's Wire-Version to be want, none for "".
func requireWireVersion(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := rec.Result().Header.Values("Wire-Version"); want == "" && len(got) != 0 || want != "" && !slices.Equal(got, []string{want}) {
		t.Errorf("Wire-Version = %q, want %q", got, want)
	}
}

// A refusal or miss of a path the API claims, under /api or its catalog,
// carries the API's Wire-Version, whichever writer answers it; one of the
// probes or of a path no route serves carries none. The description rows
// answer 200 with their media types and the version.
func TestListenerAnswersCarryTheVersionOnlyOnAPIPaths(t *testing.T) {
	srv := newHostTestServer(t)
	cases := []struct {
		method, path, host string
		want               int
		code               errcode.Code
		media, version     string
	}{
		{http.MethodPost, DumpRunPath, "attacker.example", http.StatusForbidden, "host_not_allowed", "", apiVersion},
		{http.MethodGet, httpwire.APICatalogPath, "attacker.example", http.StatusForbidden, "host_not_allowed", "", apiVersion},
		{http.MethodGet, "/healthz", "attacker.example", http.StatusForbidden, "host_not_allowed", "", ""},
		{http.MethodPost, "/api//dumps/run", "pg-autodump", http.StatusBadRequest, "non_canonical_path", "", apiVersion},
		{http.MethodGet, "/metrics/../healthz", "pg-autodump", http.StatusBadRequest, "non_canonical_path", "", ""},
		{http.MethodGet, "/api", "pg-autodump", http.StatusNotFound, "not_found", "", apiVersion},
		{http.MethodGet, "/api/nope", "pg-autodump", http.StatusNotFound, "not_found", "", apiVersion},
		{http.MethodGet, "/nope", "pg-autodump", http.StatusNotFound, "not_found", "", ""},
		{http.MethodPost, "/healthz", "pg-autodump", http.StatusNotFound, "not_found", "", ""},
		{http.MethodPost, "/readyz", "pg-autodump", http.StatusNotFound, "not_found", "", ""},
		{http.MethodPut, "/metrics", "pg-autodump", http.StatusNotFound, "not_found", "", ""},
		{http.MethodGet, httpwire.APICatalogPath + "/", "pg-autodump", http.StatusNotFound, "not_found", "", ""},
		{http.MethodGet, "/api/openapi.json", "pg-autodump", http.StatusOK, "", "application/json", apiVersion},
		{http.MethodGet, "/api/version", "pg-autodump", http.StatusOK, "", "application/json", apiVersion},
		{http.MethodGet, "/api/reference", "pg-autodump", http.StatusOK, "", "text/html", apiVersion},
		{http.MethodGet, httpwire.APICatalogPath, "pg-autodump", http.StatusOK, "", "application/linkset+json", apiVersion},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path+" as "+tc.host, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.code != "" {
				requireRefusal(t, rec, tc.code)
			} else if mt, _, err := mime.ParseMediaType(rec.Result().Header.Get("Content-Type")); err != nil || mt != tc.media {
				t.Errorf("Content-Type = %q, want %s", rec.Result().Header.Get("Content-Type"), tc.media)
			}
			requireWireVersion(t, rec, tc.version)
		})
	}
}

// HEAD reaches each probe's own handler, as GET does, with no Wire-Version.
func TestProbesAnswerHEAD(t *testing.T) {
	probe := func(name string, status int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Probe", name)
			w.WriteHeader(status)
		})
	}
	srv := mustServer(t, &Deps{
		AllowedHosts: testHosts,
		Healthz:      probe("healthz", http.StatusServiceUnavailable),
		Readyz:       probe("readyz", http.StatusNoContent),
		Metrics:      probe("metrics", http.StatusAccepted),
		Log:          discard(),
	})
	for path, want := range map[string]struct {
		name   string
		status int
	}{"/healthz": {"healthz", http.StatusServiceUnavailable}, "/readyz": {"readyz", http.StatusNoContent}, "/metrics": {"metrics", http.StatusAccepted}} {
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, path, nil))
		if got := rec.Result().Header.Get("X-Probe"); rec.Code != want.status || got != want.name {
			t.Errorf("HEAD %s = %d from %q, want %d from %q", path, rec.Code, got, want.status, want.name)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD %s body = %q, want none", path, rec.Body.String())
		}
		requireWireVersion(t, rec, "")
	}
}

// panicRecorder panics when a cycle reports its dumps, on the request's own
// goroutine, and records that it did.
type panicRecorder struct{ fired atomic.Bool }

func (p *panicRecorder) CountDumps([]dump.Result) {
	p.fired.Store(true)
	panic("injected dump recorder failure")
}

func (*panicRecorder) RecordVerdict([]dump.Result, time.Time) {}

// A handler that panics before it commits an answer is answered 500
// internal_error, a request id matching the envelope's and no-store, with the
// API's Wire-Version on an API path only: a row's panic is httpwire's to
// answer, a probe's the listener's Recoverer's.
func TestPanicBeforeCommitAnswersInternalError(t *testing.T) {
	var healthzFired atomic.Bool
	boom := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		healthzFired.Store(true)
		panic("probe handler failed")
	})
	recorder := &panicRecorder{}
	orch := dump.New(&dump.Params{
		PG: &stubPG{}, Logger: discard(), Metrics: recorder, DumpDir: t.TempDir(), DumpTimeout: 30 * time.Second, Concurrency: 1,
		Specs: []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
	})
	log, logs := capture.New()
	srv := mustServer(t, &Deps{
		AllowedHosts: testHosts,
		AuthToken:    masked.NewSecret(testToken),
		Trigger:      NewTrigger(&dump.Guard{}, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch),
		Healthz:      boom,
		Readyz:       readyPage,
		Metrics:      metricsPage(),
		Log:          log,
	})
	for path, tc := range map[string]struct {
		version string
		fired   func() bool
	}{DumpRunPath: {apiVersion, recorder.fired.Load}, "/healthz": {"", healthzFired.Load}} {
		t.Run(path, func(t *testing.T) {
			method := http.MethodGet
			if path == DumpRunPath {
				method = http.MethodPost
			}
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Authorization", testBearer)
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500 (body %s)", rec.Code, rec.Body.String())
			}
			if !tc.fired() {
				t.Fatal("the injected panic did not run, so this answer is some other failure's")
			}
			body := requireRefusal(t, rec, "internal_error")
			if got := rec.Result().Header.Get(httpserver.HeaderRequestID); got != body.RequestID {
				t.Errorf("%s = %q, want the envelope's request id %q", httpserver.HeaderRequestID, got, body.RequestID)
			}
			if got := rec.Result().Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			requireWireVersion(t, rec, tc.version)
		})
	}
	status := map[string]string{}
	for _, r := range logs.Records() {
		if r.Message != "httpserver.request.answered" {
			continue
		}
		var path, code string
		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "path":
				path = a.Value.String()
			case "status":
				code = a.Value.String()
			}
			return true
		})
		status[path] = code
	}
	if got := status["/healthz"]; got != "500" {
		t.Errorf("GET /healthz access line status = %q, want 500: Recoverer must answer inside Logging", got)
	}
}

// newHostTestServer is a server over one database whose ALLOWED_HOSTS lists
// only pg-autodump.
func newHostTestServer(t *testing.T) *http.Server {
	t.Helper()
	orch := dump.New(&dump.Params{
		PG: &stubPG{}, Logger: discard(), DumpDir: t.TempDir(), Concurrency: 1, DumpTimeout: 30 * time.Second,
		Specs: []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}},
	})
	return mustServer(t, &Deps{
		Trigger:      NewTrigger(&dump.Guard{}, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch),
		Healthz:      health.CheckHandler(health.Check{Signal: okSignal{ok: true}}),
		Readyz:       readyPage,
		Metrics:      metricsPage(),
		Log:          discard(),
		AllowedHosts: "pg-autodump",
	})
}

// requireRefusal requires rec to be the JSON error envelope for code, with a
// remediation and a request id.
func requireRefusal(t *testing.T, rec *httptest.ResponseRecorder, code errcode.Code) httpserver.ErrorResponse {
	t.Helper()
	requireJSON(t, rec)
	var body httpserver.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("refusal body %q is not the JSON error envelope: %v", rec.Body.String(), err)
	}
	if body.Code != code || body.Remediation == "" || body.RequestID == "" {
		t.Errorf("refusal = %+v, want code %q with a remediation and a request id", body, code)
	}
	return body
}

// requireJSON requires rec's committed Content-Type to be application/json.
func requireJSON(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	ct := rec.Result().Header.Get("Content-Type")
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

// A cycle lock that cannot be taken (its directory is a file) ran nothing:
// a 500 in the JSON error envelope whose message names no path, never the
// 429 that says another run holds the cycle.
func TestDumpCycleFailureIsAJSONRefusal(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pg := &stubPG{}
	srv := newTestServerInDir(t, pg, testToken, file)

	rec := post(t, srv, testBearer)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("dump run with an unusable cycle lock: status = %d, want 500", rec.Code)
	}
	requireRefusal(t, rec, "cycle_coordination_failed")
	if strings.Contains(rec.Body.String(), file) {
		t.Errorf("refusal body %q quotes the lock path, want the detail only in the log", rec.Body.String())
	}
	if got := pg.dumpCalls.Load(); got != 0 {
		t.Errorf("Dump calls = %d, want 0", got)
	}
}

// decodeRun decodes a 200 dumps.run answer, refusing a member DumpRun does
// not declare.
func decodeRun(t *testing.T, rec *httptest.ResponseRecorder) DumpRun {
	t.Helper()
	var run DumpRun
	dec := json.NewDecoder(rec.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&run); err != nil {
		t.Fatalf("answer %q is not a DumpRun: %v", rec.Body.String(), err)
	}
	return run
}

// requireDumpFailed requires rec to be the dump_failed envelope and answers
// its detail.
func requireDumpFailed(t *testing.T, rec *httptest.ResponseRecorder) DumpFailure {
	t.Helper()
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body %s)", rec.Code, rec.Body.String())
	}
	requireRefusal(t, rec, "dump_failed")
	var env struct {
		Detail DumpFailure `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("dump_failed body %q: %v", rec.Body.String(), err)
	}
	return env.Detail
}

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/httpwire/httpwiretest"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/spec"
)

func testTrigger(t *testing.T, pg dump.PGTool, specs []spec.DBSpec) *Trigger {
	t.Helper()
	orch := dump.New(&dump.Params{
		PG: pg, Logger: discard(), DumpDir: t.TempDir(), Specs: specs,
		DumpTimeout: 30 * time.Second, Concurrency: 1,
	})
	return NewTrigger(&dump.Guard{}, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch, discard())
}

var oneDB = []spec.DBSpec{{Host: "h", Port: 5432, DBName: "db", User: "u"}}

func TestContract(t *testing.T) {
	get := func(path string) *http.Request { return httptest.NewRequest(http.MethodGet, path, nil) }
	run := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, DumpRunPath, nil)
		r.Header.Set("Authorization", "Bearer sekret")
		return r
	}
	for name, pg := range map[string]*stubPG{"run ok": {}, "run failed": {exit: 1}} {
		t.Run(name, func(t *testing.T) {
			api, err := newAPI(&Deps{Trigger: testTrigger(t, pg, oneDB), AuthToken: masked.NewSecret("sekret")}, discard())
			if err != nil {
				t.Fatal(err)
			}
			httpwiretest.Contract(t, api, []httpwiretest.Case{
				{Row: rowDumpsRun, Request: run()},
				{Row: "document.get", Request: get("/api/openapi.json")},
				{Row: "document.reference", Request: get("/api/reference")},
				{Row: "document.api_catalog", Request: get("/.well-known/api-catalog")},
			})
		})
	}
}

// Every answer the API writes links its description (RFC 8631), refusals
// and misses included, so a caller holding any answer finds the document.
func TestLinkHeaderOnEveryAnswer(t *testing.T) {
	const want = `</api/openapi.json>; rel="service-desc"; type="application/json", </api/reference>; rel="service-doc"; type="text/html"`
	srv := newTestServer(t, &stubPG{}, "sekret")
	for name, tc := range map[string]struct {
		method, path, auth string
		status             int
	}{
		"run":          {http.MethodPost, DumpRunPath, "Bearer sekret", http.StatusOK},
		"refused":      {http.MethodPost, DumpRunPath, "Bearer wrong", http.StatusUnauthorized},
		"miss":         {http.MethodPost, "/dump", "", http.StatusNotFound},
		"wrong method": {http.MethodGet, DumpRunPath, "", http.StatusMethodNotAllowed},
		"document":     {http.MethodGet, "/api/openapi.json", "", http.StatusOK},
		"reference":    {http.MethodGet, "/api/reference", "", http.StatusOK},
		"api catalog":  {http.MethodGet, "/.well-known/api-catalog", "", http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			srv.Handler.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.status, rec.Body.String())
			}
			if got := rec.Header().Get("Link"); got != want {
				t.Errorf("Link = %q, want %q", got, want)
			}
		})
	}
}

// The description needs no token even when AUTH_TOKEN guards dumps.run.
func TestDescriptionNeedsNoBearer(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, "sekret")
	for _, path := range []string{"/api/openapi.json", "/api/reference", "/.well-known/api-catalog"} {
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s with no bearer = %d, want 200", path, rec.Code)
		}
	}
}

// A path no row serves, the old POST /dump included, answers the not_found
// envelope, never a redirect, and runs nothing.
func TestMissesAnswer404Envelope(t *testing.T) {
	paths := []string{"/", "/dump", "/api", "/api/", "/api/dump", "/api/dumps", "/api/dumps/run/", "/api/dumps/run/x"}
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		for _, path := range paths {
			t.Run(method+" "+strings.ReplaceAll(path, "/", "_"), func(t *testing.T) {
				pg := &stubPG{}
				srv := newTestServer(t, pg, "")
				rec := httptest.NewRecorder()
				srv.Handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
				if rec.Code != http.StatusNotFound {
					t.Fatalf("%s %s = %d, want 404 (body %s)", method, path, rec.Code, rec.Body.String())
				}
				if got := rec.Header().Get("Location"); got != "" {
					t.Errorf("%s %s carries Location %q, want no redirect", method, path, got)
				}
				requireRefusal(t, rec, "not_found")
				if got := pg.dumpCalls.Load(); got != 0 {
					t.Errorf("Dump calls = %d, want 0", got)
				}
			})
		}
	}
}

// readCounter counts its Reads.
type readCounter struct{ reads int }

func (c *readCounter) Read(p []byte) (int, error) {
	c.reads++
	return copy(p, "{}"), nil
}

// dumps.run ignores its body: whatever is sent, and however large, it is
// never read and the run answers as usual.
func TestDumpBodyIsIgnored(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, "")
	body := &readCounter{}
	req := httptest.NewRequest(http.MethodPost, DumpRunPath, body)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = 2 << 20
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if body.reads != 0 {
		t.Errorf("body read %d times, want never", body.reads)
	}
}

// A run with more failures than a dump_failed detail lists still answers
// dump_failed, its counts exact and its detail inside httpwire's 4 KiB bound,
// whether 20 entries fit or the names are long enough that fewer do.
func TestDumpFailedDetailStaysUnderTheBound(t *testing.T) {
	const databases = 25
	for name, tc := range map[string]struct {
		host string
		// all20 is whether every listed slot fits; long names fit fewer.
		all20 bool
	}{
		"short names": {host: "h", all20: true},
		"long names":  {host: strings.Repeat("h", 200)},
	} {
		t.Run(name, func(t *testing.T) {
			specs := make([]spec.DBSpec, databases)
			for i := range specs {
				specs[i] = spec.DBSpec{Host: tc.host, Port: 5432, DBName: "db" + strconv.Itoa(i) + strings.Repeat("d", 300*(len(tc.host)-1)/199), User: "u"}
			}
			srv := mustServer(t, &Deps{Trigger: testTrigger(t, &stubPG{exit: 1}, specs), Healthz: readyPage, Readyz: readyPage, Metrics: readyPage, Log: discard()})
			rec := post(t, srv, "")
			f := requireDumpFailed(t, rec)
			if f.Total != databases || f.Failed != databases {
				t.Errorf("counts = %d databases, %d failed, want %d and %d", f.Total, f.Failed, databases, databases)
			}
			if n := len(f.Failures); tc.all20 && n != maxFailures || !tc.all20 && (n < 1 || n >= maxFailures) {
				t.Errorf("listed %d failures, want %d when all fit, else 1 to %d", n, maxFailures, maxFailures-1)
			}
			for _, e := range f.Failures {
				if len(e.Database) > maxName {
					t.Errorf("database %d bytes, want it cut to %d", len(e.Database), maxName)
				}
			}
			var env struct {
				Detail json.RawMessage `json:"detail"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Detail) >= 4096 {
				t.Errorf("detail is %d bytes (err %v), want under 4096", len(env.Detail), err)
			}
		})
	}
}

func TestClipKeepsWholeRunes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 3, "abc"},
		{"abcd", 3, "abc"},
		{"a\u00e9", 2, "a"},
		{"a\u00e9", 3, "a\u00e9"},
		{"\u20ac\u20ac", 4, "\u20ac"},
	} {
		if got := clip(tc.in, tc.n); got != tc.want {
			t.Errorf("clip(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

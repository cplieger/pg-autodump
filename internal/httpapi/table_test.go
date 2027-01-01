package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/httpwire/httpwiretest"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/docs"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/spec"
)

func testTrigger(t *testing.T, pg dump.PGTool, specs []spec.DBSpec) *Trigger {
	t.Helper()
	orch := dump.New(&dump.Params{
		PG: pg, Logger: discard(), DumpDir: t.TempDir(), Specs: specs,
		DumpTimeout: 30 * time.Second, Concurrency: 1,
	})
	return NewTrigger(&dump.Guard{}, scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(discard())), orch)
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
		"miss":         {http.MethodPost, "/api/dump", "", http.StatusNotFound},
		"api root":     {http.MethodGet, "/api", "", http.StatusNotFound},
		"api slash":    {http.MethodGet, "/api/", "", http.StatusNotFound},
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
			if got := rec.Result().Header.Get("Link"); got != want {
				t.Errorf("Link = %q, want %q", got, want)
			}
		})
	}
}

func TestDescriptionNeedsNoBearer(t *testing.T) {
	for name, token := range map[string]string{"no token": "", "token": "sekret"} {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t, &stubPG{}, token)
			for _, path := range []string{"/api/openapi.json", "/api/reference", "/.well-known/api-catalog"} {
				rec := httptest.NewRecorder()
				srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != http.StatusOK {
					t.Errorf("GET %s with no bearer = %d, want 200", path, rec.Code)
				}
			}
		})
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
				srv := newTestServer(t, pg, testToken)
				rec := httptest.NewRecorder()
				srv.Handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
				if rec.Code != http.StatusNotFound {
					t.Fatalf("%s %s = %d, want 404 (body %s)", method, path, rec.Code, rec.Body.String())
				}
				if got := rec.Result().Header.Get("Location"); got != "" {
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

// readCounter counts its Reads of a two-byte body.
type readCounter struct {
	reads int
	body  strings.Reader
}

func (c *readCounter) Read(p []byte) (int, error) {
	c.reads++
	return c.body.Read(p)
}

// dumps.run ignores its body: whatever is sent, and however large, it is
// never read and the run answers as usual.
func TestDumpBodyIsIgnored(t *testing.T) {
	srv := newTestServer(t, &stubPG{}, testToken)
	body := &readCounter{body: *strings.NewReader("{}")}
	req := httptest.NewRequest(http.MethodPost, DumpRunPath, body)
	req.Header.Set("Authorization", testBearer)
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
		host       string
		dbPad      int
		wantListed int
	}{
		"short names": {host: "h", wantListed: 20},
		// Each entry is 501 bytes of JSON once the name is cut to 255, so six
		// fit failureBudget.
		"long names": {host: strings.Repeat("h", 200), dbPad: 300, wantListed: 6},
	} {
		t.Run(name, func(t *testing.T) {
			specs := make([]spec.DBSpec, databases)
			for i := range specs {
				specs[i] = spec.DBSpec{Host: tc.host, Port: 5432, DBName: "db" + strconv.Itoa(i) + strings.Repeat("d", tc.dbPad), User: "u"}
			}
			srv := mustServer(t, &Deps{AllowedHosts: testHosts, AuthToken: masked.NewSecret(testToken), Trigger: testTrigger(t, &stubPG{exit: 1}, specs), Healthz: readyPage, Readyz: readyPage, Metrics: readyPage, Log: discard()})
			rec := post(t, srv, testBearer)
			f := requireDumpFailed(t, rec)
			if f.Total != databases || f.Failed != databases {
				t.Errorf("counts = %d databases, %d failed, want %d and %d", f.Total, f.Failed, databases, databases)
			}
			if n := len(f.Failures); n != tc.wantListed {
				t.Errorf("listed %d failures, want %d", n, tc.wantListed)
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

// The served document lists every outcome code, and both outcome fields name
// that enum, so a client generated from it can match on them.
func TestDocumentListsEveryOutcome(t *testing.T) {
	type schema struct {
		Enum       []string `json:"enum"`
		Properties map[string]struct {
			Ref string `json:"$ref"`
		} `json:"properties"`
	}
	var doc struct {
		Components struct {
			Schemas map[string]schema `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(docs.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.Components.Schemas["Outcome"].Enum; !slices.Equal(got, Outcome("").Values()) {
		t.Errorf("Outcome enum = %q, want %q", got, Outcome("").Values())
	}
	for _, shape := range []string{"DatabaseResult", "FailedDatabase"} {
		if got := doc.Components.Schemas[shape].Properties["outcome"].Ref; got != "#/components/schemas/Outcome" {
			t.Errorf("%s.outcome $ref = %q, want the Outcome enum", shape, got)
		}
	}
}

// The served document declares AUTH_TOKEN as an HTTP bearer scheme, which
// dumps.run alone requires, so a generated client sends the token there and
// nowhere else.
func TestDocumentDeclaresTheBearerScheme(t *testing.T) {
	type op struct {
		Security []map[string][]string `json:"security"`
	}
	var doc struct {
		Components struct {
			SecuritySchemes map[string]struct {
				Type   string `json:"type"`
				Scheme string `json:"scheme"`
			} `json:"securitySchemes"`
		} `json:"components"`
		Paths map[string]map[string]op `json:"paths"`
	}
	if err := json.Unmarshal(docs.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	if s, ok := doc.Components.SecuritySchemes["auth_token"]; !ok || s.Type != "http" || s.Scheme != "bearer" || len(doc.Components.SecuritySchemes) != 1 {
		t.Errorf("securitySchemes = %+v, want auth_token alone, an http bearer", doc.Components.SecuritySchemes)
	}
	if _, ok := doc.Paths[DumpRunPath]["post"]; !ok {
		t.Fatalf("the document has no POST %s operation", DumpRunPath)
	}
	for path, ops := range doc.Paths {
		for method, o := range ops {
			want := 0
			if path == DumpRunPath && method == "post" {
				want = 1
				if len(o.Security) != 1 || len(o.Security[0]) != 1 || o.Security[0]["auth_token"] == nil {
					t.Errorf("%s %s security = %v, want [{auth_token: []}]", method, path, o.Security)
				}
			}
			if len(o.Security) != want {
				t.Errorf("%s %s has %d security requirements, want %d", method, path, len(o.Security), want)
			}
		}
	}
}

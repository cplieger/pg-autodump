package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/pg-autodump/internal/config"
	"github.com/cplieger/pg-autodump/internal/httpapi"
)

// newReadyzServer serves /readyz as runServer wires it, over DB_SPECS and a
// stopping channel standing in for the signal context's Done.
func newReadyzServer(t *testing.T, dbSpecs string, stopping <-chan struct{}) (*http.Server, *readiness) {
	t.Helper()
	cfg, _, err := config.Load(lookupFrom(map[string]string{"DB_SPECS": dbSpecs}))
	if err != nil {
		t.Fatal(err)
	}
	rd := newReadiness(cfg.Specs, stopping)
	srv, err := httpapi.NewServer(&httpapi.Deps{
		Healthz:      http.NotFoundHandler(),
		Readyz:       rd,
		Metrics:      http.NotFoundHandler(),
		Log:          discardLogger(),
		AllowedHosts: testHosts,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, rd
}

// pgServer is a TCP listener standing in for a PostgreSQL server; it accepts
// and closes every connection. It returns the listener's port.
func pgServer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// closedPort is a loopback port nothing listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func readyz(t *testing.T, srv *http.Server) int {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Body.Len() != 0 {
		t.Errorf("GET /readyz body = %q, want none", rec.Body.String())
	}
	return rec.Code
}

func entry(port int, db string) string {
	return "127.0.0.1:" + strconv.Itoa(port) + ":" + db + ":u"
}

// /readyz is 200 only while every server a valid DB_SPECS entry names accepts
// a connection, and 503 with no valid entry to reach.
func TestReadyzFollowsDatabaseReachability(t *testing.T) {
	up, otherUp, down := pgServer(t), pgServer(t), closedPort(t)
	cases := []struct {
		name, specs string
		want        int
	}{
		{"every_server_answers", entry(up, "app") + " " + entry(up, "other") + " " + entry(otherUp, "app"), http.StatusOK},
		{"one_server_down", entry(up, "app") + " " + entry(down, "app"), http.StatusServiceUnavailable},
		{"only_server_down", entry(down, "app"), http.StatusServiceUnavailable},
		{"invalid_entry_beside_a_valid_one", entry(up, "app") + " not-a-spec", http.StatusOK},
		{"no_valid_entry", "not-a-spec", http.StatusServiceUnavailable},
		{"no_entry", "", http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newReadyzServer(t, tc.specs, nil)
			if got := readyz(t, srv); got != tc.want {
				t.Errorf("GET /readyz with DB_SPECS %q = %d, want %d", tc.specs, got, tc.want)
			}
		})
	}
}

// Once the signal context ends, /readyz answers 503 for good, so a balancer
// stops routing before the listener drains, however reachable the servers.
func TestReadyzIsUnavailableOnceStopping(t *testing.T) {
	stopping := make(chan struct{})
	srv, _ := newReadyzServer(t, entry(pgServer(t), "app"), stopping)
	if got := readyz(t, srv); got != http.StatusOK {
		t.Fatalf("GET /readyz before stopping = %d, want 200", got)
	}
	close(stopping)
	if got := readyz(t, srv); got != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz once stopping = %d, want 503", got)
	}
}

// Stopping that begins while the servers are being dialled wins over their
// answer.
func TestReadyzIsUnavailableWhenStoppingDuringTheCheck(t *testing.T) {
	stopping := make(chan struct{})
	srv, rd := newReadyzServer(t, entry(pgServer(t), "app"), stopping)
	rd.dial = func(context.Context, string) error { close(stopping); return nil }
	if got := readyz(t, srv); got != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz with stopping begun mid-check = %d, want 503", got)
	}
}

// A probe once stopping has begun dials nothing, even with the cached verdict
// expired.
func TestReadyzDialsNothingOnceStopping(t *testing.T) {
	stopping := make(chan struct{})
	srv, rd := newReadyzServer(t, entry(pgServer(t), "app"), stopping)
	var dials atomic.Int32
	rd.dial = func(context.Context, string) error { dials.Add(1); return nil }
	close(stopping)
	if got := readyz(t, srv); got != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz once stopping = %d, want 503", got)
	}
	if got := dials.Load(); got != 0 {
		t.Errorf("GET /readyz once stopping dialled %d times, want 0", got)
	}
}

// The check is shared, so a prober that already gave up does not cancel the
// dials and record the servers as unreachable.
func TestReadyzCheckIgnoresTheRequestContext(t *testing.T) {
	srv, rd := newReadyzServer(t, entry(pgServer(t), "app"), nil)
	rd.dial = func(ctx context.Context, _ string) error { return ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("GET /readyz from a prober that gave up = %d, want 200", rec.Code)
	}
}

// One check answers every probe for readyzReuse, concurrent ones included, so
// an unauthenticated flood dials each server at most once per window however
// many databases it holds, and a server's change shows on the first probe
// after the window.
func TestReadyzReusesOneCheckPerWindow(t *testing.T) {
	first := pgServer(t)
	srv, rd := newReadyzServer(t, entry(first, "app")+" "+entry(first, "other")+" "+entry(pgServer(t), "app"), nil)
	var dials atomic.Int32
	var failing atomic.Bool
	rd.dial = func(context.Context, string) error {
		dials.Add(1)
		if failing.Load() {
			return net.ErrClosed
		}
		return nil
	}
	var mu sync.Mutex
	now := time.Unix(1_000_000, 0)
	rd.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); now = now.Add(d) }

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if got := readyz(t, srv); got != http.StatusOK {
				t.Errorf("concurrent GET /readyz = %d, want 200", got)
			}
		})
	}
	wg.Wait()
	if got := dials.Load(); got != 2 {
		t.Errorf("20 concurrent probes dialled %d times, want 2 (one per server)", got)
	}

	failing.Store(true)
	advance(readyzReuse - time.Second)
	if got := readyz(t, srv); got != http.StatusOK {
		t.Errorf("GET /readyz inside the window = %d, want the reused 200", got)
	}
	if got := dials.Load(); got != 2 {
		t.Errorf("a probe inside the window dialled; dials = %d, want 2", got)
	}

	advance(time.Second)
	if got := readyz(t, srv); got != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz after the window with the servers down = %d, want 503", got)
	}
	if got := dials.Load(); got != 4 {
		t.Errorf("dials after the window = %d, want 4", got)
	}
}

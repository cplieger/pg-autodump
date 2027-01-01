package httpapi

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
)

// hostsServer is a listener whose ALLOWED_HOSTS is raw, logging to the
// returned recorder.
func hostsServer(t *testing.T, raw string) (*http.Server, *capture.Recorder) {
	t.Helper()
	log, rec := capture.New()
	return mustServer(t, &Deps{
		AllowedHosts: raw,
		Healthz:      health.CheckHandler(health.Check{Signal: okSignal{ok: true}}),
		Readyz:       readyPage,
		Metrics:      metricsPage(),
		Log:          log,
	}), rec
}

// The dropped-entries warning names each dropped entry by its one-based
// position in ALLOWED_HOSTS, never by its value.
func TestAllowedHostsWarningNamesPositions(t *testing.T) {
	const canary = "pgad-canary"
	_, rec := hostsServer(t, "ok.example,http://"+canary+"/x,,"+canary+"/path")
	got, ok := rec.AttrValue("dropping ALLOWED_HOSTS entries", "positions")
	if !ok || got != "2,4" {
		t.Errorf("positions = %q (present %v), want \"2,4\"; records %v", got, ok, rec.Messages())
	}
	for _, r := range rec.Records() {
		if recordCarries(&r, canary) {
			t.Errorf("record %q carries an entry's value", r.Message)
		}
	}
}

// A dropped entry leaves the others applying: a listed Host passes, an
// unlisted one is refused, and no "no usable entry" warning fires.
func TestAllowedHostsDropsOnlyTheBadEntry(t *testing.T) {
	srv, rec := hostsServer(t, "http://pg-autodump/x,pg-autodump")
	if got := hostStatus(srv, "pg-autodump:9472", "192.0.2.7:4000"); got != http.StatusOK {
		t.Errorf("listed Host = %d, want 200", got)
	}
	if got := hostStatus(srv, "attacker.example", "192.0.2.7:4000"); got != http.StatusForbidden {
		t.Errorf("unlisted Host = %d, want 403", got)
	}
	if got, ok := rec.AttrValue("dropping ALLOWED_HOSTS entries", "positions"); !ok || got != "1" {
		t.Errorf("positions = %q (present %v), want \"1\"", got, ok)
	}
	if rec.Contains("no usable entry") {
		t.Errorf("warned of no usable entry with one left; records %v", rec.Messages())
	}
}

// A set list whose every entry is dropped refuses every Host but the
// container's own requests, and says so.
func TestAllowedHostsAllDroppedRefusesAllButLoopback(t *testing.T) {
	srv, rec := hostsServer(t, "http://pg-autodump/x,pg-autodump/path")
	if got := hostStatus(srv, "pg-autodump", "192.0.2.7:4000"); got != http.StatusForbidden {
		t.Errorf("Host the dropped entries named = %d, want 403", got)
	}
	if got := hostStatus(srv, "127.0.0.1:9472", "127.0.0.1:4000"); got != http.StatusOK {
		t.Errorf("loopback request = %d, want 200", got)
	}
	if got, ok := rec.AttrValue("ALLOWED_HOSTS has no usable entry", "setting"); !ok || got != "ALLOWED_HOSTS" {
		t.Errorf("no-usable-entry setting = %q (present %v), want ALLOWED_HOSTS; records %v", got, ok, rec.Messages())
	}
}

// Unset is the normal case: nothing is logged, and only the container's own
// requests pass: a loopback peer with a loopback Host, never the compose
// service.
func TestAllowedHostsUnsetIsSilent(t *testing.T) {
	for name, raw := range map[string]string{"unset": "", "blank entries": " , "} {
		t.Run(name, func(t *testing.T) {
			srv, rec := hostsServer(t, raw)
			if rec.Len() != 0 {
				t.Errorf("records %v, want none", rec.Messages())
			}
			if got := hostStatus(srv, "pg-autodump", "192.0.2.7:4000"); got != http.StatusForbidden {
				t.Errorf("remote Host = %d, want 403", got)
			}
			if got := hostStatus(srv, "127.0.0.1:9472", "127.0.0.1:4000"); got != http.StatusOK {
				t.Errorf("loopback request = %d, want 200", got)
			}
			if got := hostStatus(srv, "pg-autodump:9472", "127.0.0.1:4000"); got != http.StatusForbidden {
				t.Errorf("loopback request naming the service = %d, want 403", got)
			}
			if got := hostStatus(srv, "127.0.0.1:9472", "192.0.2.7:4000"); got != http.StatusForbidden {
				t.Errorf("remote request naming a loopback address = %d, want 403", got)
			}
		})
	}
}

// The healthcheck asks the one address LISTEN_ADDR binds, so that address needs
// no entry. A LISTEN_ADDR that binds more, or loopback, lists none.
func TestTheBoundAddressIsAllowed(t *testing.T) {
	for _, tc := range []struct {
		listen, host string
		want         int
	}{
		{"192.0.2.10:9472", "192.0.2.10:9472", http.StatusOK},
		{"192.0.2.10:9472", "192.0.2.11:9472", http.StatusForbidden},
		{"[2001:db8::10]:9472", "[2001:db8::10]:9472", http.StatusOK},
		{":9472", "192.0.2.10:9472", http.StatusForbidden},
		{"0.0.0.0:9472", "0.0.0.0:9472", http.StatusForbidden},
		{"[::]:9472", "[::]:9472", http.StatusForbidden},
		{"127.0.0.1:9472", "127.0.0.1:9472", http.StatusForbidden},
	} {
		t.Run(tc.listen+" asked as "+tc.host, func(t *testing.T) {
			srv := mustServer(t, &Deps{ListenAddr: tc.listen, Healthz: health.CheckHandler(health.Check{Signal: okSignal{ok: true}}), Readyz: readyPage, Metrics: metricsPage(), Log: discard()})
			if got := hostStatus(srv, tc.host, "192.0.2.10:4000"); got != tc.want {
				t.Errorf("status = %d, want %d", got, tc.want)
			}
		})
	}
}

// The warning about a list with no usable entry does not count the bound
// address as one.
func TestAllowedHostsAllDroppedWarnsBesideABoundAddress(t *testing.T) {
	log, rec := capture.New()
	allowedHosts("http://pg-autodump/x", "192.0.2.10:9472", log)
	if got, ok := rec.AttrValue("ALLOWED_HOSTS has no usable entry", "setting"); !ok || got != "ALLOWED_HOSTS" {
		t.Errorf("no-usable-entry setting = %q (present %v), want ALLOWED_HOSTS; records %v", got, ok, rec.Messages())
	}
}

// hostStatus is the status srv gives a GET /healthz with host as its Host
// from remote.
func hostStatus(srv *http.Server, host, remote string) int {
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host, req.RemoteAddr = host, remote
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, req)
	return rec.Code
}

// recordCarries reports whether sub appears in r's message or any attribute
// value, groups included.
func recordCarries(r *slog.Record, sub string) bool {
	found := strings.Contains(r.Message, sub)
	r.Attrs(func(a slog.Attr) bool {
		found = found || strings.Contains(a.Value.Resolve().String(), sub)
		return !found
	})
	return found
}

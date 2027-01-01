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

// A set list whose every entry is dropped refuses every name and says so.
func TestAllowedHostsAllDroppedRefusesEveryName(t *testing.T) {
	srv, rec := hostsServer(t, "http://pg-autodump/x,,pg-autodump/path")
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

// Unset logs nothing. A Host that is an IP address or localhost passes from
// anywhere, so the healthcheck reaches whatever address LISTEN_ADDR binds; a
// name needs its entry, from inside the container too.
func TestAllowedHostsUnsetAdmitsAddressesAlone(t *testing.T) {
	for name, raw := range map[string]string{"unset": "", "blank entries": " , "} {
		t.Run(name, func(t *testing.T) {
			srv, rec := hostsServer(t, raw)
			if rec.Len() != 0 {
				t.Errorf("records %v, want none", rec.Messages())
			}
			for _, tc := range []struct {
				host, remote string
				want         int
			}{
				{"127.0.0.1:9472", "127.0.0.1:4000", http.StatusOK},
				{"[::1]:9472", "[::1]:4000", http.StatusOK},
				{"192.0.2.10:9472", "192.0.2.10:4000", http.StatusOK},
				{"[2001:db8::10]:9472", "[2001:db8::7]:4000", http.StatusOK},
				{"localhost:9472", "192.0.2.7:4000", http.StatusOK},
				{"pg-autodump:9472", "192.0.2.7:4000", http.StatusForbidden},
				{"pg-autodump:9472", "127.0.0.1:4000", http.StatusForbidden},
				{"rebind.example:9472", "192.0.2.7:4000", http.StatusForbidden},
			} {
				if got := hostStatus(srv, tc.host, tc.remote); got != tc.want {
					t.Errorf("Host %s from %s = %d, want %d", tc.host, tc.remote, got, tc.want)
				}
			}
		})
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

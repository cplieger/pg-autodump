package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/slogx/capture"
)

// The dropped-entries warning names each dropped entry by its one-based
// position in ALLOWED_HOSTS, never by its value.
func TestAllowedHostsWarningNamesPositions(t *testing.T) {
	const canary = "pgad-canary"
	log, rec := capture.New()
	allowedHosts([]string{"ok.example", "http://" + canary + "/x", "", canary + "/path"}, log)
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
	log, rec := capture.New()
	policy := allowedHosts([]string{"http://pg-autodump/x", "pg-autodump"}, log)
	if got := hostStatus(policy, "pg-autodump:9472", "192.0.2.7:4000"); got != http.StatusOK {
		t.Errorf("listed Host = %d, want 200", got)
	}
	if got := hostStatus(policy, "attacker.example", "192.0.2.7:4000"); got != http.StatusForbidden {
		t.Errorf("unlisted Host = %d, want 403", got)
	}
	if got, ok := rec.AttrValue("dropping ALLOWED_HOSTS entries", "positions"); !ok || got != "1" {
		t.Errorf("positions = %q (present %v), want \"1\"", got, ok)
	}
	if rec.Contains("no usable entry") {
		t.Errorf("warned of no usable entry with one left; records %v", rec.Messages())
	}
}

// A set list whose every entry is dropped refuses every Host but a loopback
// request with a loopback Host, and says so.
func TestAllowedHostsAllDroppedRefusesAllButLoopback(t *testing.T) {
	log, rec := capture.New()
	policy := allowedHosts([]string{"http://pg-autodump/x", "pg-autodump/path"}, log)
	if got := hostStatus(policy, "pg-autodump", "192.0.2.7:4000"); got != http.StatusForbidden {
		t.Errorf("Host the dropped entries named = %d, want 403", got)
	}
	if got := hostStatus(policy, "127.0.0.1:9472", "127.0.0.1:4000"); got != http.StatusOK {
		t.Errorf("loopback request = %d, want 200", got)
	}
	if got, ok := rec.AttrValue("ALLOWED_HOSTS has no usable entry", "setting"); !ok || got != "ALLOWED_HOSTS" {
		t.Errorf("no-usable-entry setting = %q (present %v), want ALLOWED_HOSTS; records %v", got, ok, rec.Messages())
	}
}

// Unset is the normal case: nothing is logged, and only a loopback request
// with a loopback Host passes, not one naming the compose service.
func TestAllowedHostsUnsetIsSilent(t *testing.T) {
	for name, raw := range map[string]string{"unset": "", "blank entries": " , "} {
		t.Run(name, func(t *testing.T) {
			log, rec := capture.New()
			policy := allowedHosts(strings.Split(raw, ","), log)
			if rec.Len() != 0 {
				t.Errorf("records %v, want none", rec.Messages())
			}
			if got := hostStatus(policy, "pg-autodump", "192.0.2.7:4000"); got != http.StatusForbidden {
				t.Errorf("remote Host = %d, want 403", got)
			}
			if got := hostStatus(policy, "127.0.0.1:9472", "127.0.0.1:4000"); got != http.StatusOK {
				t.Errorf("loopback request = %d, want 200", got)
			}
			if got := hostStatus(policy, "pg-autodump:9472", "127.0.0.1:4000"); got != http.StatusForbidden {
				t.Errorf("loopback request naming the service = %d, want 403", got)
			}
		})
	}
}

// hostStatus is the status policy's middleware gives a GET /healthz with
// host as its Host from remote.
func hostStatus(policy *httpserver.HostPolicy, host, remote string) int {
	h := policy.Middleware()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host, req.RemoteAddr = host, remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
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

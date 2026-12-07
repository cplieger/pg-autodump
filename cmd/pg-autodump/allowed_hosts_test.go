package main

import (
	"log/slog"
	"strings"
	"testing"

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

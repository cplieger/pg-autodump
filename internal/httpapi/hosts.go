package httpapi

import (
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/cplieger/go/httpserver/v3"
)

// allowedHosts is the policy of raw, the ALLOWED_HOSTS value: the listed Host
// names, the local requests httpserver.WithLoopbackExempt admits, and the
// address listenAddr binds, which the healthcheck and trigger then ask. An
// entry no Host can match is dropped with a warning naming its one-based
// position; a set list left with no entry warns again.
func allowedHosts(raw, listenAddr string, log *slog.Logger) *httpserver.HostPolicy {
	entries := httpserver.SplitHostSetting(raw)
	policy, refused := httpserver.ParseHostSetting(allowedHostsSetting, append(slices.Clip(entries), boundAddress(listenAddr)...),
		httpserver.WithLoopbackExempt(true), httpserver.WithHostAllowlistLogger(log))
	if len(refused.Setting) > 0 {
		log.Warn("dropping ALLOWED_HOSTS entries no Host can match; use bare host names or IPs, with no scheme, path or port-only value",
			"setting", allowedHostsSetting, "positions", oneBased(refused.Setting))
		if len(refused.Setting) == len(entries) {
			log.Warn("ALLOWED_HOSTS has no usable entry, so every Host but the container's own is refused",
				"setting", allowedHostsSetting)
		}
	}
	return policy
}

// boundAddress is the one address listenAddr binds, none when it binds every
// address or loopback, whose callers are exempt already.
func boundAddress(listenAddr string) []string {
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.IsUnspecified() || addr.IsLoopback() {
		return nil
	}
	return []string{host}
}

// oneBased renders zero-based indexes as the one-based, comma-separated
// positions an operator counts in a list setting.
func oneBased(indexes []int) string {
	parts := make([]string, len(indexes))
	for i, n := range indexes {
		parts[i] = strconv.Itoa(n + 1)
	}
	return strings.Join(parts, ",")
}

package httpapi

import (
	"log/slog"
	"strconv"
	"strings"

	"github.com/cplieger/go/httpserver/v3"
)

// allowedHosts is the policy of raw, the ALLOWED_HOSTS value, refusing
// through errs: the listed Host names, plus a loopback request with a
// loopback Host or a request to the listener's own address with that address
// as Host, so an unset list serves only those. An entry no Host can match is dropped with a warning naming its
// one-based position; a set list left with no entry warns again.
func allowedHosts(raw string, log *slog.Logger, errs httpserver.ErrorResponder) *httpserver.HostPolicy {
	policy, refused := httpserver.ParseHostSetting(AllowedHostsSetting, httpserver.SplitHostSetting(raw),
		httpserver.WithLoopbackExempt(true), httpserver.WithHostAllowlistLogger(log),
		httpserver.WithHostResponder(errs))
	if len(refused.Setting) > 0 {
		log.Warn("dropping ALLOWED_HOSTS entries no Host can match; use bare host names or IPs, with no scheme, path or port-only value",
			"setting", AllowedHostsSetting, "positions", oneBased(refused.Setting))
		if policy.Size() == 0 {
			log.Warn("ALLOWED_HOSTS has no usable entry, so every Host but the container's own is refused",
				"setting", AllowedHostsSetting)
		}
	}
	return policy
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

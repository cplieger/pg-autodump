package main

import (
	"fmt"
	"io"
	"time"

	"github.com/cplieger/go/health/v2/probe"
	"github.com/cplieger/pg-autodump/internal/config"
)

// healthProbeTimeout sits inside the Dockerfile's 5s HEALTHCHECK --timeout, so
// a hung endpoint fails with a written reason instead of Docker's kill.
const healthProbeTimeout = 4 * time.Second

// probeHealth is `pg-autodump health`: it exits 0 only when GET /healthz
// answers 2xx within timeout, so Docker and an outside prober read one
// verdict, and a listener that stopped answering fails too.
func probeHealth(stderr io.Writer, lookupenv func(string) (string, bool), timeout time.Duration) int {
	// Only LISTEN_ADDR is read: a config the server refuses to start on
	// leaves nothing listening, which the request below reports, and a
	// stalled token-file mount cannot eat the probe's time before it asks.
	addr := config.ListenAddr(lookupenv)
	url, err := probe.LocalURL(addr, "/healthz")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "unhealthy: LISTEN_ADDR %q: %v\n", addr, err)
		return 1
	}
	return probe.Check(stderr, timeout, url)
}

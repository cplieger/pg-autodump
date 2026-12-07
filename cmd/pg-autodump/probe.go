package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/cplieger/go/health/v2/probe"
	"github.com/cplieger/pg-autodump/internal/config"
)

// healthProbeTimeout sits inside the Dockerfile's 5s HEALTHCHECK --timeout, so
// a hung endpoint fails with a written reason instead of Docker's kill.
const healthProbeTimeout = 4 * time.Second

// listenAddrInvalid is what health and trigger print for a LISTEN_ADDR they
// cannot turn into a URL; it never quotes the value, which can hold anything
// an operator pasted.
const listenAddrInvalid = "LISTEN_ADDR is not a host:port address with a port from 1 to 65535, such as :9472"

// localTransport sends trigger's request to the listener in the
// same container: no proxy, whatever HTTP_PROXY says, and no idle connection.
var localTransport = &http.Transport{DisableKeepAlives: true}

// probeHealth is `pg-autodump health`: it exits 0 only when GET /healthz
// answers 2xx within timeout, so Docker and an outside prober read one
// verdict, and a listener that stopped answering fails too.
func probeHealth(stderr io.Writer, lookupenv func(string) (string, bool), timeout time.Duration) int {
	// Only LISTEN_ADDR is read: a config the server refuses to start on
	// leaves nothing listening, which the request below reports, and a
	// stalled token-file mount cannot eat the probe's time before it asks.
	url, err := probe.LocalURL(config.ListenAddr(lookupenv), "/healthz")
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "unhealthy: "+listenAddrInvalid)
		return 1
	}
	return probe.Check(stderr, timeout, url)
}

// requestFailure names the class of a local request that got no answer. The
// error's own text quotes the URL, and so LISTEN_ADDR's host.
func requestFailure(err error) string {
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timed out"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "was refused: nothing listens on that port"
	case errors.As(err, &dnsErr):
		return "failed: its host name does not resolve"
	default:
		return "failed before an answer arrived"
	}
}

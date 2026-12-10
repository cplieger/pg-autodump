package main

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cplieger/pg-autodump/internal/spec"
)

// readyzDialBudget bounds one readiness check's dials, all servers at once,
// inside the 5-second timeout a prober gives /readyz.
const readyzDialBudget = 2 * time.Second

// readyzReuse is how long one check's verdict answers later probes. /readyz
// needs no token, so without it every request would open a TCP connection to
// each configured server.
const readyzReuse = 5 * time.Second

// readiness answers GET /readyz: 200 while every PostgreSQL server a valid
// DB_SPECS entry names accepts a TCP connection, which is what a dump needs
// first, and 503 when one does not, when DB_SPECS has no valid entry, and for
// good once stopping closes. It reads no dump result: a failed dump is
// /healthz's.
type readiness struct {
	stopping <-chan struct{}
	dial     func(ctx context.Context, addr string) error
	now      func() time.Time
	checked  time.Time // guarded by mu
	// servers are the distinct host:port pairs of the valid specs.
	servers []string
	mu      sync.Mutex
	ready   bool // guarded by mu
}

// newReadiness builds /readyz over specs; stopping is the signal context's
// Done channel, which closes before httpserver.Run drains the listener.
func newReadiness(specs []spec.DBSpec, stopping <-chan struct{}) *readiness {
	seen := make(map[string]bool, len(specs))
	var servers []string
	for _, s := range specs {
		if s.Invalid != "" {
			continue
		}
		addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
		if !seen[addr] {
			seen[addr] = true
			servers = append(servers, addr)
		}
	}
	return &readiness{stopping: stopping, dial: dialServer, now: time.Now, servers: servers}
}

// dialServer opens and closes one TCP connection to addr.
func dialServer(ctx context.Context, addr string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

// ServeHTTP answers 200 while ready and 503 otherwise, with no body. Stopping
// is read before the check, so no dial runs once it has begun, and again after
// it, so stopping that begins during the dials still answers 503.
func (r *readiness) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	if r.isStopping() || !r.reachable() || r.isStopping() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (r *readiness) isStopping() bool {
	select {
	case <-r.stopping:
		return true
	default:
		return false
	}
}

// reachable reports whether every server accepted a connection, reusing a
// verdict younger than readyzReuse. mu is held across the dials so that
// concurrent probes share one check rather than each dialling every server.
func (r *readiness) reachable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := r.now(); !r.checked.IsZero() && now.Sub(r.checked) < readyzReuse {
		return r.ready
	}
	r.ready = r.dialAll()
	r.checked = r.now()
	return r.ready
}

// dialAll is detached from any request: the verdict is shared and cached, so
// one prober walking away must not record the servers as unreachable.
func (r *readiness) dialAll() bool {
	if len(r.servers) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), readyzDialBudget)
	defer cancel()
	errs := make([]error, len(r.servers))
	var wg sync.WaitGroup
	for i, addr := range r.servers {
		wg.Go(func() { errs[i] = r.dial(ctx, addr) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return false
		}
	}
	return true
}

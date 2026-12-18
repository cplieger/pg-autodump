package dump

import (
	"log/slog"
	"sync"
	"time"

	"github.com/cplieger/go/filesafe"
)

// The lines reachNotes logs.
const (
	reachWideMsg  = "dump path reachable beyond its owner"
	reachOwnerMsg = "dump path back to owner-only"
)

// reachNotes remembers which dump paths principals besides their owner can
// reach, so such a reach logs when it starts or changes and when it ends,
// never on every cycle. Who can reach the operator's backup folder is the
// operator's call, set by its mode or the access-control list its folders
// pass on, so a reach is a warning and never fails a dump.
type reachNotes struct {
	log  *slog.Logger
	now  func() time.Time
	wide map[dumpPath]wideReach // guarded by mu
	mu   sync.Mutex
}

// dumpPath names a path under DUMP_DIR by its server folder and, for a dump
// file, its database, never by the DUMP_DIR value.
type dumpPath struct{ server, db string }

// wideReach is a reported reach and when it was first reported.
type wideReach struct {
	since time.Time
	reach filesafe.Reach
}

// note records r, the reach filesafe reported for p, which is nil when only
// the owner can reach p. It logs while holding mu, so concurrent workers log
// their transitions in the order they happen.
func (n *reachNotes) note(p dumpPath, r *filesafe.Reach) {
	n.mu.Lock()
	defer n.mu.Unlock()
	prev, wide := n.wide[p]
	switch {
	case r == nil && wide:
		delete(n.wide, p)
		n.log.Info(reachOwnerMsg, append(p.attrs(), "duration", n.now().Sub(prev.since))...)
	case r != nil && (!wide || prev.reach != *r):
		if !wide {
			prev.since = n.now()
		}
		n.wide[p] = wideReach{since: prev.since, reach: *r}
		n.log.Warn(reachWideMsg, append(p.attrs(), "reach", r.String())...)
	}
}

func (p dumpPath) attrs() []any {
	attrs := []any{"setting", "DUMP_DIR", "server", p.server}
	if p.db != "" {
		attrs = append(attrs, "db", p.db)
	}
	return attrs
}

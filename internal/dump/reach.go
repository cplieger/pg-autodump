package dump

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/cplieger/go/filesafe"
)

const (
	reachWideMsg  = "dump.path.reach_wide"
	reachOwnerMsg = "dump.path.reach_owner_only"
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

// dumpPath names a path under DUMP_DIR by its server folder and, for a
// database's kept dumps, the database, never by the DUMP_DIR value.
type dumpPath struct{ server, db string }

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

// keptDumpsReach is who besides the owner can reach any of db's kept dumps in
// dir (isKeptDump), nil for the owner alone. Each good dump reads them all
// again, so a wide older dump keeps the warning until it is pruned or
// narrowed. published, the dump just written, counts with the reach its write
// reported; a kept dump it cannot judge, or another user's, counts as
// unproven.
func keptDumpsReach(dir, db, published string, publishedReach *filesafe.Reach) *filesafe.Reach {
	unproven := &filesafe.Reach{Kind: filesafe.ReachUnproven}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return unproven
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return unproven
	}
	reach := publishedReach
	for _, e := range entries {
		if e.Name() == published || !isKeptDump(e, db) {
			continue
		}
		r, err := dumpReach(root, e.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			r = unproven
		}
		reach = wider(reach, r)
	}
	return reach
}

func dumpReach(root *os.Root, name string) (*filesafe.Reach, error) {
	f, _, err := filesafe.OpenRegularInRootNoFollow(root, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return filesafe.CheckDataFile(f)
}

// wider is the reach of both a and b, unproven when either is.
func wider(a, b *filesafe.Reach) *filesafe.Reach {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	kind := filesafe.ReachFile
	if a.Kind == filesafe.ReachUnproven || b.Kind == filesafe.ReachUnproven {
		kind = filesafe.ReachUnproven
	}
	return &filesafe.Reach{Kind: kind, Principals: a.Principals | b.Principals}
}

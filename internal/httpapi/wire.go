package httpapi

import "github.com/cplieger/pg-autodump/internal/dump"

// maxDatabases is above any DB_SPECS: Linux caps one environment string at
// 128 KiB (MAX_ARG_STRLEN) and an entry takes at least 6 bytes.
const maxDatabases = 1 << 16

const (
	maxName   = 255
	maxDetail = 1024
	// maxFailures caps the failed entries a dump_failed detail lists.
	maxFailures = 20
)

// DumpRun is a dump run's answer: one entry per configured database, in
// DB_SPECS order.
type DumpRun struct {
	Databases DatabaseResults `json:"databases"`
}

// DatabaseResults are a run's per-database outcomes.
type DatabaseResults []DatabaseResult

// Count bounds a run to the databases one DB_SPECS can list.
func (DatabaseResults) Count() (lo, hi int) { return 1, maxDatabases }

// DatabaseResult is one database's outcome. An invalid DB_SPECS entry has
// host and database "<invalid>" and port 0.
type DatabaseResult struct {
	Host     Name    `json:"host"`
	Database Name    `json:"database"`
	Outcome  Outcome `json:"outcome"`
	Detail   Detail  `json:"detail"`
	Port     Port    `json:"port"`
	Bytes    Size    `json:"bytes"`
}

// DumpFailure is the dump_failed detail: the run's database and failure
// counts, and its first failed databases, as many as fit the detail's
// bound and at most 20. The log holds a line for every database.
type DumpFailure struct {
	Failures FailedDatabases `json:"failures"`
	Total    Tally           `json:"databases"`
	Failed   Tally           `json:"failed"`
}

// FailedDatabases are a dump_failed detail's failed databases.
type FailedDatabases []FailedDatabase

// Count bounds the failed databases one detail lists.
func (FailedDatabases) Count() (lo, hi int) { return 1, maxFailures }

// FailedDatabase is one failed database in a dump_failed detail.
type FailedDatabase struct {
	Host     Name    `json:"host"`
	Database Name    `json:"database"`
	Outcome  Outcome `json:"outcome"`
}

// Name is a host or database name, cut to its bound.
type Name string

// Bytes bounds a name.
func (Name) Bytes() (lo, hi int) { return 1, maxName }

// Detail is the outcome's line for an operator, which never carries
// PostgreSQL's own error text.
type Detail string

// Bytes bounds a detail line.
func (Detail) Bytes() (lo, hi int) { return 0, maxDetail }

// Port is a database server's TCP port.
type Port int

// Range bounds a port; 0 is an invalid entry's.
func (Port) Range() (lo, hi int64) { return 0, 65535 }

// Size is a dump file's size in bytes.
type Size int64

// Range bounds a size to the integers a JSON number holds exactly.
func (Size) Range() (lo, hi int64) { return 0, 1<<53 - 1 }

// Tally is a count of a run's databases.
type Tally int

// Range bounds a tally to the databases one DB_SPECS can list.
func (Tally) Range() (lo, hi int64) { return 0, maxDatabases }

// Outcome is a database's dump outcome.
type Outcome string

// Values lists every outcome.
func (Outcome) Values() []string {
	reasons := dump.Reasons()
	out := make([]string, len(reasons))
	for i, r := range reasons {
		out[i] = string(r)
	}
	return out
}

package httpapi

import "github.com/cplieger/pg-autodump/internal/dump"

// maxText bounds every text member of a dump answer.
const maxText = 1024

// DumpRun is a dump run's answer: one entry per configured database, in
// DB_SPECS order.
type DumpRun struct {
	Databases DatabaseResults `json:"databases"`
}

// DatabaseResults are a run's per-database outcomes.
type DatabaseResults []DatabaseResult

// Count bounds a run to the databases one DB_SPECS can list.
func (DatabaseResults) Count() (lo, hi int) { return 0, 10000 }

// DatabaseResult is one database's outcome. An invalid DB_SPECS entry has
// host and database "<invalid>" and port 0.
type DatabaseResult struct {
	Host     Text    `json:"host"`
	Database Text    `json:"database"`
	Outcome  Outcome `json:"outcome"`
	Detail   Detail  `json:"detail"`
	Port     Port    `json:"port"`
	Bytes    Size    `json:"bytes"`
}

// Text is a host or database name.
type Text string

// Bytes bounds a name.
func (Text) Bytes() (lo, hi int) { return 1, maxText }

// Detail is the outcome's line for an operator, which never carries
// PostgreSQL's own error text.
type Detail string

// Bytes bounds a detail line.
func (Detail) Bytes() (lo, hi int) { return 0, maxText }

// Port is a database server's TCP port.
type Port int

// Range bounds a port; 0 is an invalid entry's.
func (Port) Range() (lo, hi int64) { return 0, 65535 }

// Size is a dump file's size in bytes.
type Size int64

// Range bounds a size to the integers a JSON number holds exactly.
func (Size) Range() (lo, hi int64) { return 0, 1<<53 - 1 }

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

package spec

import (
	"strings"
	"testing"
)

// A malformed entry keeps no field parsed before its refusal, since an
// earlier field can hold a pasted credential, and its refusal names the
// entry's one-based position in DB_SPECS.
func TestParseRefusalKeepsNoEarlierField(t *testing.T) {
	const canary = "pgadcanary"
	specs := Parse("h:5432:db:u " + canary + ":notaport:db:u h:5432:" + canary + ":-u")
	if len(specs) != 3 {
		t.Fatalf("Parse returned %d specs, want 3", len(specs))
	}
	for i, wantPrefix := range map[int]string{1: "entry 2: port", 2: "entry 3: user"} {
		s := specs[i]
		if !strings.HasPrefix(s.Invalid, wantPrefix) {
			t.Errorf("specs[%d].Invalid = %q, want prefix %q", i, s.Invalid, wantPrefix)
		}
		if s.Host != "" || s.DBName != "" || s.User != "" || s.Port != 0 {
			t.Errorf("specs[%d] = %+v, want every field but Invalid empty", i, s)
		}
		if strings.Contains(s.Invalid, canary) {
			t.Errorf("specs[%d].Invalid = %q carries an entry's value", i, s.Invalid)
		}
	}
}

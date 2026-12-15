package httpapi

import (
	"testing"

	"github.com/cplieger/go/errcode"
	"github.com/cplieger/go/httpserver/v3/httpservertest"
)

// The package writes exactly codeSpecs plus the httpserver codes it answers
// itself, and every one reaches the client with a remediation.
func TestCodeSpecs_matchSource(t *testing.T) {
	written := make(map[errcode.Code]errcode.Spec, len(codeSpecs))
	for code, s := range codeSpecs {
		written[code] = errcode.Spec{Status: s.Status, Remediation: s.Remediation, NoEffect: s.NoEffect}
	}
	httpservertest.CheckCodeSpecs(t, ".", written)
	for _, code := range []errcode.Code{"unauthorized", "host_not_allowed", "too_many_auth_failures", "internal_error", "non_canonical_path"} {
		if spec, ok := catalog.Lookup(code); !ok || spec.Remediation == "" {
			t.Errorf("catalog has no remediation for %q", code)
		}
	}
}

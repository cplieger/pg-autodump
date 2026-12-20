package httpapi

import (
	"testing"

	"github.com/cplieger/go/errcode"
	"github.com/cplieger/go/httpserver/v3/httpservertest"
	"github.com/cplieger/go/httpwire"
)

// The package writes exactly codeSpecs plus not_found, which the listener's
// fallback answers at the catalog's built-in spec, and every code it answers
// reaches the client with a remediation.
func TestCodeSpecs_matchSource(t *testing.T) {
	written := make(map[errcode.Code]errcode.Spec, len(codeSpecs)+1)
	for code, s := range codeSpecs {
		written[code] = errcode.Spec{Status: s.Status, Remediation: s.Remediation, NoEffect: s.NoEffect}
	}
	notFound, _ := catalog.Lookup(httpwire.CodeNotFound)
	written[httpwire.CodeNotFound] = errcode.Spec{Status: notFound.Status, Remediation: notFound.Remediation, NoEffect: notFound.NoEffect}
	httpservertest.CheckCodeSpecs(t, ".", written)
	for _, code := range []errcode.Code{"unauthorized", "host_not_allowed", "too_many_auth_failures", "internal_error", "non_canonical_path", "not_found"} {
		if spec, ok := catalog.Lookup(code); !ok || spec.Remediation == "" {
			t.Errorf("catalog has no remediation for %q", code)
		}
	}
}

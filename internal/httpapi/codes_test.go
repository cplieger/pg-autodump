package httpapi

import (
	"testing"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/httpserver/v3/httpservertest"
	"github.com/cplieger/go/httpwire"
)

// Every code this package's source writes is codeSpecs' or not_found, which
// the fallback writes at the catalog's built-in spec, and every code the
// listener answers, the library writers' included, has a remediation.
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

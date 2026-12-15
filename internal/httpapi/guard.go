package httpapi

import (
	"net/http"
	"strings"

	"github.com/cplieger/go/errcode"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/masked"
)

// bearerGuard admits dumps.run only with the configured bearer token, and
// everyone when none is configured (open mode). The description rows are
// public either way.
type bearerGuard struct {
	verify httpserver.StaticTokenVerifier
	open   bool
}

var _ httpwire.Guard = bearerGuard{}

// newBearerGuard pre-hashes token, so each request hashes only the
// presented value and compares fixed-length digests in constant time.
func newBearerGuard(token masked.Secret) bearerGuard {
	if token.IsZero() {
		return bearerGuard{open: true}
	}
	return bearerGuard{verify: httpserver.NewStaticTokenVerifier(token.Reveal())}
}

func (g bearerGuard) Admit(r *http.Request, row string, _ httpwire.Access, _ bool) httpwire.Admission {
	if g.open || row != rowDumpsRun || presentsValidBearer(g.verify, r) {
		return httpwire.Admitted(r.Context(), httpwire.Anonymous(), "")
	}
	// RFC 9110 section 11.6.1: a 401 names at least one challenge.
	return httpwire.Refuse(httpwire.Anonymous(),
		&httpwire.Error{Code: codeUnauthorized, Message: "missing or invalid bearer token"},
		httpserver.Challenge{Scheme: "Bearer"}.String())
}

func (bearerGuard) Codes(a httpwire.Access) []errcode.Code { return GuardCodes(a) }

// presentsValidBearer reports whether r carries a well-formed Authorization
// bearer that verifies against the configured token. The guard and the
// auth-failure throttle's predicate share it, so the two never drift on what
// counts as a valid credential.
func presentsValidBearer(verify httpserver.StaticTokenVerifier, r *http.Request) bool {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	// RFC 9110 section 11.1: the auth scheme is case-insensitive.
	return ok && strings.EqualFold(scheme, "Bearer") && verify.Verify(token)
}

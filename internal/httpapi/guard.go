package httpapi

import (
	"net/http"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
)

// tokenPrincipal is the key credential of a request carrying AUTH_TOKEN, the
// one bucket the key rate charges.
const tokenPrincipal = "auth_token"

// bearerChallenge is a 401's WWW-Authenticate (RFC 9110 section 11.6.1).
var bearerChallenge = textsafe.Challenge{Scheme: "Bearer"}.String()

// bearerGuard admits dumps.run only with the configured bearer token, and
// nothing while no token is configured. The description rows are public.
type bearerGuard struct {
	token bearerToken
}

var _ httpwire.Guard = bearerGuard{}

func newBearerGuard(token masked.Secret) bearerGuard {
	return bearerGuard{token: newBearerToken(token)}
}

func (g bearerGuard) Admit(r *http.Request, _ string, a httpwire.Access, _ bool) httpwire.Admission {
	switch {
	case a.Class == httpwire.Public:
		return httpwire.Admitted(r.Context(), httpwire.Anonymous(), "")
	case !g.token.set:
		return httpwire.Refuse(httpwire.Anonymous(),
			&httpwire.Error{Code: codeUnauthorized, Message: "no AUTH_TOKEN is configured, so every request is refused"},
			bearerChallenge)
	case g.token.valid(r):
		return httpwire.Admitted(r.Context(), httpwire.KeyPrincipal(tokenPrincipal, nil), schemeAuthToken)
	}
	return httpwire.Refuse(httpwire.Anonymous(),
		&httpwire.Error{Code: codeUnauthorized, Message: "missing or invalid bearer token"},
		bearerChallenge)
}

func (bearerGuard) Codes(a httpwire.Access) []errcode.Code { return GuardCodes(a) }

// bearerToken checks a request's bearer against the configured token. The
// guard and the limits on failed requests share it, so they never drift on
// what counts as a credential and as a valid one.
type bearerToken struct {
	verify httpserver.StaticTokenVerifier
	set    bool
}

// newBearerToken pre-hashes token, so each request hashes only the
// presented value and compares fixed-length digests in constant time.
func newBearerToken(token masked.Secret) bearerToken {
	if token.IsZero() {
		return bearerToken{}
	}
	return bearerToken{verify: httpserver.NewStaticTokenVerifier(token), set: true}
}

// check reports whether r carries a bearer credential that
// textsafe.BearerCredential reads, and whether it matches the configured
// token, which none does while no token is configured.
func (b bearerToken) check(r *http.Request) (presented, valid bool) {
	credential, ok := textsafe.BearerCredential(r.Header)
	return ok, ok && b.set && b.verify.Verify(credential)
}

func (b bearerToken) valid(r *http.Request) bool {
	_, valid := b.check(r)
	return valid
}

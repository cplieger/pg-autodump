package httpapi

import (
	"net/http"

	"github.com/cplieger/go/errcode"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/textsafe"
)

// tokenPrincipal is the key credential of a request carrying AUTH_TOKEN, the
// one bucket the key rate charges.
const tokenPrincipal = "auth_token"

// bearerChallenge is a 401's WWW-Authenticate (RFC 9110 section 11.6.1).
var bearerChallenge = httpserver.Challenge{Scheme: "Bearer"}.String()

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
	case g.token.presented(r):
		return httpwire.Admitted(r.Context(), httpwire.KeyPrincipal(tokenPrincipal, nil), schemeAuthToken)
	}
	return httpwire.Refuse(httpwire.Anonymous(),
		&httpwire.Error{Code: codeUnauthorized, Message: "missing or invalid bearer token"},
		bearerChallenge)
}

func (bearerGuard) Codes(a httpwire.Access) []errcode.Code { return GuardCodes(a) }

// bearerToken checks a request's bearer against the configured token. The
// guard and the auth-failure throttle's predicate share it, so the two never
// drift on what counts as a valid credential.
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
	return bearerToken{verify: httpserver.NewStaticTokenVerifier(token.Reveal()), set: true}
}

// presented reports whether r carries a bearer credential that
// textsafe.BearerCredential reads and that matches the configured token;
// false whenever no token is configured. That reader takes one Authorization
// line, the scheme Bearer in any case, one or more spaces and never a tab,
// then a token68 credential, the alphabet config.Load checks AUTH_TOKEN
// against.
func (b bearerToken) presented(r *http.Request) bool {
	if !b.set {
		return false
	}
	credential, ok := textsafe.BearerCredential(r.Header)
	return ok && b.verify.Verify(credential)
}

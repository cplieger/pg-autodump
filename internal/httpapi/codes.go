package httpapi

import (
	"net/http"
	"reflect"
	"time"

	"github.com/cplieger/go/errcode"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/httpwire"
)

// allowedHostsSetting is the setting the listener's Host allowlist is parsed
// from; the host_not_allowed remediation names it, so a refused client is
// pointed at that setting.
const allowedHostsSetting = "ALLOWED_HOSTS"

// The codes dumps.run answers besides its 200.
const (
	codeUnauthorized errcode.Code = "unauthorized"
	codeInProgress   errcode.Code = "dump_in_progress"
	codeShuttingDown errcode.Code = "shutting_down"
	codeCycleFailed  errcode.Code = "cycle_coordination_failed"
	codeNoDatabases  errcode.Code = "no_databases_configured"
)

// CodeDumpFailed refuses a run in which a database failed; its detail is a
// DumpFailure.
const CodeDumpFailed errcode.Code = "dump_failed"

// codeSpecs are the codes pg-autodump answers that no library lists, and one
// library code it re-words; httpservertest.CheckCodeSpecs holds them to the
// source. unauthorized is PreLookup, as httpwire requires of every code a
// guard declares.
var codeSpecs = map[errcode.Code]httpwire.Spec{
	codeUnauthorized: {Status: http.StatusUnauthorized, Remediation: "Set AUTH_TOKEN or AUTH_TOKEN_FILE on pg-autodump, then send that token as Authorization: Bearer <token>.", NoEffect: true, PreLookup: true},
	codeInProgress:   {Status: http.StatusTooManyRequests, Remediation: "Wait for the running dump to finish, then send the request again.", RetryAfter: time.Minute, NoEffect: true},
	codeShuttingDown: {Status: http.StatusServiceUnavailable, Remediation: "Send the request again once pg-autodump has restarted.", NoEffect: true},
	codeCycleFailed:  {Status: http.StatusInternalServerError, Remediation: "Read the 'cycle coordination failed' line in pg-autodump's log, fix what it names, then send the request again.", NoEffect: true},
	// A run with no databases still records a failed run, so the container
	// turns unhealthy: the request had an effect.
	codeNoDatabases: {Status: http.StatusInternalServerError, Remediation: "Set DB_SPECS to the databases to dump, then restart pg-autodump."},
	CodeDumpFailed:  {Status: http.StatusInternalServerError, Detail: reflect.TypeFor[DumpFailure](), Remediation: "Read the failed databases in detail and each database's 'dump <outcome>' line in pg-autodump's log, fix what failed, then run again."},
	// The failed-token throttle's code, re-worded so its remediation names
	// the token both with AUTH_TOKEN set and with none set.
	httpwire.CodeTooManyAuthFailures: {Status: http.StatusTooManyRequests, Remediation: "Wait for the Retry-After delay, then send the token AUTH_TOKEN or AUTH_TOKEN_FILE sets as Authorization: Bearer <token>. With neither set, set one on pg-autodump and restart it first.", NoEffect: true, PreLookup: true},
}

// GuardCodes are the codes the bearer guard may answer for a row with
// Access a: none on a Public row.
func GuardCodes(a httpwire.Access) []errcode.Code {
	if a.Class == httpwire.Public {
		return nil
	}
	return []errcode.Code{codeUnauthorized}
}

// catalog is every code the listener answers, with its status and
// remediation. Its codes are program data, so a refusal is a bug in this file
// and stops the process at start.
var catalog = func() *httpwire.Catalog {
	c, err := httpwire.NewCatalog(codeSpecs,
		httpwire.PlainSpecs(httpserver.HostRefusalSpecs(allowedHostsSetting)))
	if err != nil {
		panic(err)
	}
	return c
}()

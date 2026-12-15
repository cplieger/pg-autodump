package httpapi

import (
	"net/http"
	"reflect"
	"slices"

	"github.com/cplieger/go/errcode"
	"github.com/cplieger/go/httpwire"
)

// prefix is the path every API row is served under.
const prefix = "/api"

const (
	rowDumpsRun = "dumps.run"
	dumpRunRow  = "/dumps/run"
	// schemeAuthToken is AUTH_TOKEN sent as a bearer token.
	schemeAuthToken = "auth_token"
)

// DumpRunPath is the dumps.run row's full path, which `pg-autodump trigger`
// calls.
const DumpRunPath = prefix + dumpRunRow

// Table answers pg-autodump's API table, every row under prefix.
func Table() *httpwire.Table {
	return &httpwire.Table{
		Catalog: catalog,
		Prefix:  prefix,
		Schemes: []httpwire.Scheme{{Name: schemeAuthToken, Kind: httpwire.SchemeBearer}},
		Areas: []httpwire.Area{
			{Name: "dumps", Description: "A dump run dumps and verifies every configured database once."},
			{Name: "document", Description: "This API's own description: its OpenAPI document, its reference page and its RFC 9727 API catalog."},
		},
		Endpoints: slices.Concat([]httpwire.Endpoint{{
			Name: rowDumpsRun, Method: http.MethodPost, Path: dumpRunRow,
			Summary: "Run a dump of every database",
			Description: "Dumps and verifies every database in `DB_SPECS` once, and answers when the run ends, which can take minutes. " +
				"Send the token `AUTH_TOKEN` or `AUTH_TOKEN_FILE` sets as `Authorization: Bearer <token>`. With neither set, every request is refused `unauthorized`. " +
				"A client past its failed-token limit is answered `too_many_auth_failures` before the API, and a token over its request rate `rate_limited`. " +
				"The body is ignored and never read. A client that disconnects does not stop the run. " +
				"A run in which any database failed answers `dump_failed`, whose `detail` counts the databases and the failures and lists the first failed ones; the log holds a line for every database.",
			Access:   httpwire.Access{Class: httpwire.Key, Schemes: []string{schemeAuthToken}},
			Response: reflect.TypeFor[DumpRun](),
			Codes:    []errcode.Code{codeInProgress, codeShuttingDown, codeCycleFailed, codeNoDatabases, CodeDumpFailed},
		}}, descriptionRows()),
	}
}

// descriptionRows are the API's description rows, served on the API's own
// paths and at /.well-known/api-catalog.
func descriptionRows() []httpwire.Endpoint {
	return []httpwire.Endpoint{
		httpwire.DocumentEndpoint("document.get"),
		httpwire.ReferenceEndpoint("document.reference"),
		httpwire.APICatalogEndpoint("document.api_catalog"),
	}
}

// descriptionBindings bind descriptionRows.
func descriptionBindings() []httpwire.Binding {
	return []httpwire.Binding{
		httpwire.DocumentBinding("document.get"),
		httpwire.ReferenceBinding("document.reference"),
		httpwire.APICatalogBinding("document.api_catalog"),
	}
}

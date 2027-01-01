package httpapi

import (
	"net/http"
	"reflect"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/httpwire"
)

const prefix = "/api"

const (
	rowDumpsRun = "dumps.run"
	dumpRunRow  = "/dumps/run"
	// schemeAuthToken is AUTH_TOKEN sent as a bearer token.
	schemeAuthToken = "auth_token"
)

// DumpRunPath is the dumps.run row's full path.
const DumpRunPath = prefix + dumpRunRow

// Table answers pg-autodump's API table: the dump row and the description
// rows.
func Table() *httpwire.Table {
	description := httpwire.DescriptionAdapter()
	return &httpwire.Table{
		Catalog: catalog,
		Prefix:  prefix,
		Schemes: []httpwire.Scheme{{Name: schemeAuthToken, Kind: httpwire.SchemeBearer}},
		Areas: []httpwire.Area{
			{Name: "dumps", Description: "A dump run dumps and verifies every configured database once."},
		},
		Adapters: []httpwire.AdapterUse{{
			Adapter: &description,
			Mount:   []string{httpwire.DocumentRow, httpwire.VersionRow, httpwire.ReferenceRow, httpwire.APICatalogRow},
		}},
		Endpoints: []httpwire.Endpoint{{
			Name: rowDumpsRun, Method: http.MethodPost, Path: dumpRunRow,
			Summary: "Run a dump of every database",
			Description: "Dumps and verifies every database in `DB_SPECS` once and answers with that run's results when it ends, which can take minutes, after any rerun a one-shot `run` asked for meanwhile. " +
				"Send the token `AUTH_TOKEN` or `AUTH_TOKEN_FILE` sets as `Authorization: Bearer <token>`. With neither set, every request that reaches the token check is refused `unauthorized`. " +
				"A client past its failed-token limit is answered `too_many_auth_failures` before the API, and a token over its request rate `rate_limited`. " +
				"The body is not used. A client that disconnects does not stop the run. " +
				"A run in which any database failed answers `dump_failed`, whose `detail` counts the databases and the failures and lists the first failed ones; the log holds a line for every database.",
			Access:   httpwire.Access{Class: httpwire.Key, Schemes: []string{schemeAuthToken}},
			Response: reflect.TypeFor[DumpRun](),
			// too_many_auth_failures is the failed-token throttle's, in front
			// of the API on this row alone.
			Codes: []errcode.Code{codeInProgress, codeShuttingDown, codeCycleFailed, codeNoDatabases, CodeDumpFailed, httpwire.CodeTooManyAuthFailures},
		}},
	}
}

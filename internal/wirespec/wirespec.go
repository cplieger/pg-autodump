// Package wirespec is the wiregen registry of pg-autodump's API table: the
// generator writes the OpenAPI document and its reference from it, and the
// freshness test compares the committed files with it. Build time only: the
// server binary never imports it.
package wirespec

import (
	"github.com/cplieger/go/httpwire"
	"github.com/cplieger/go/wiregen/v3"
	"github.com/cplieger/pg-autodump/internal/httpapi"
)

// The generated files, relative to the module root.
const (
	DocumentFile      = "docs/openapi.json"
	ReferenceHTML     = "docs/api-reference.html"
	ReferenceMarkdown = "docs/api-reference.md"
)

// Registry answers the registry of pg-autodump's derived table.
func Registry() (*wiregen.Registry, error) {
	d, err := httpwire.Derive(httpapi.Table(), httpapi.GuardCodes)
	if err != nil {
		return nil, err
	}
	return &wiregen.Registry{Table: d, Enums: []wiregen.EnumRef{wiregen.StringEnum[httpapi.Outcome]()}, OpenAPI: wiregen.OpenAPIInfo{
		Title: "pg-autodump", Version: "3",
		Description: "The API that runs a dump of every configured PostgreSQL database on demand.",
	}}, nil
}

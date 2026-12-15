// Package docs holds pg-autodump's committed OpenAPI document and API reference,
// which wiregen writes from the API table.
package docs

import _ "embed"

// OpenAPI is the committed document the API serves through document.get.
//
//go:embed openapi.json
var OpenAPI []byte

// Reference is the committed API reference page, rendered from OpenAPI in
// the same wiregen run; the API serves it through document.reference.
//
//go:embed api-reference.html
var Reference []byte

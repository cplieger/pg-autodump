// Command wiregen writes pg-autodump's OpenAPI document and API reference from its
// API table. Run it from the module root.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cplieger/go/wiregen/v3"
	"github.com/cplieger/pg-autodump/internal/wirespec"
)

func main() {
	r, err := wirespec.Registry()
	if err == nil {
		err = r.Generate(context.Background(), options(".")...)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wiregen:", err)
		os.Exit(1)
	}
}

// options write every output under root, the module root for the committed
// files and a scratch directory for the freshness test.
func options(root string) []wiregen.Option {
	return []wiregen.Option{
		wiregen.WithOpenAPIFiles(filepath.Join(root, wirespec.DocumentFile)),
		wiregen.WithReferenceFiles(filepath.Join(root, wirespec.ReferenceHTML), filepath.Join(root, wirespec.ReferenceMarkdown)),
	}
}

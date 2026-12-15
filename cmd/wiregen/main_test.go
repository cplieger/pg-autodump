package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/cplieger/pg-autodump/internal/wirespec"
)

// TestGeneratedFilesFresh fails when the committed OpenAPI document or API
// reference differs from what `go run ./cmd/wiregen` writes now. CI's wiregen
// drift step diffs only *.gen.* files, so this test is the check that holds
// these files.
func TestGeneratedFilesFresh(t *testing.T) {
	t.Chdir("../..")
	r, err := wirespec.Registry()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if err := r.Generate(t.Context(), options(tmp)...); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{wirespec.DocumentFile, wirespec.ReferenceHTML, wirespec.ReferenceMarkdown} {
		want, werr := os.ReadFile(filepath.Join(tmp, f))
		got, gerr := os.ReadFile(f)
		if werr != nil || gerr != nil || !bytes.Equal(got, want) {
			t.Errorf("%s is not what the generator writes; run go run ./cmd/wiregen and commit the result", f)
		}
	}
}

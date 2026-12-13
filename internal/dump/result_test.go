package dump

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	tests := []struct {
		ctxErr   error
		name     string
		want     Reason
		exitCode int
		kind     FailKind
	}{
		{name: "deadline wins", exitCode: 1, ctxErr: context.DeadlineExceeded, kind: FailConnect, want: reasonTimeout},
		{name: "cancel wins", exitCode: 1, ctxErr: context.Canceled, kind: FailAuth, want: reasonKilled},
		{name: "connect", exitCode: 0, ctxErr: nil, kind: FailConnect, want: reasonConnectError},
		{name: "auth", exitCode: 0, ctxErr: nil, kind: FailAuth, want: reasonAuthError},
		{name: "version", exitCode: 0, ctxErr: nil, kind: FailVersion, want: reasonVersionMismatch},
		{name: "generic exit", exitCode: 2, ctxErr: nil, kind: FailNone, want: ReasonPGError},
		{name: "clean none", exitCode: 0, ctxErr: nil, kind: FailNone, want: reasonOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classify(tt.exitCode, tt.ctxErr, tt.kind); got != tt.want {
				t.Fatalf("classify = %q, want %q", got, tt.want)
			}
		})
	}
}

// stderr must never reach the response body; logs only.
func TestResultBodyDetail(t *testing.T) {
	for _, r := range []Reason{ReasonPGError, reasonTruncated, reasonOther} {
		res := Result{Reason: r, Detail: "dump failed: FATAL secret-schema does not exist"}
		if got := res.BodyDetail(); got != string(r) {
			t.Errorf("BodyDetail() for %q = %q, want the reason word %q (stderr must not reach the body)", r, got, string(r))
		}
	}

	ok := Result{Reason: ReasonOK, Detail: "ok (5 bytes)"}
	if got := ok.BodyDetail(); got != "ok (5 bytes)" {
		t.Errorf("BodyDetail() ok = %q, want %q", got, "ok (5 bytes)")
	}

	mkdir := Result{Reason: reasonMkdirFailed, Detail: "cannot create server dir /dumps/h_5432: permission denied"}
	if got := mkdir.BodyDetail(); got != mkdir.Detail {
		t.Errorf("BodyDetail() mkdir_failed = %q, want the operator-facing detail %q", got, mkdir.Detail)
	}

	empty := Result{Reason: reasonConnectError}
	if got := empty.BodyDetail(); got != "connect_error" {
		t.Errorf("BodyDetail() empty detail = %q, want the reason word", got)
	}
}

// TestReasonsListsEveryReason keeps Reasons complete: dumps_total declares its
// result values from it, and recording a Reason outside that list panics.
func TestReasonsListsEveryReason(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var declared []Reason
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for n := range ast.Preorder(f) {
			gd, ok := n.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			// An untyped spec with values after a Reason spec still lands in a
			// Reason field, so it counts while the block's last type is Reason.
			isReason := false
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				if vs.Type != nil {
					typ, ok := vs.Type.(*ast.Ident)
					isReason = ok && typ.Name == "Reason"
				}
				if !isReason {
					continue
				}
				for _, v := range vs.Values {
					lit, ok := v.(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s: a Reason constant is not a string literal", fset.Position(v.Pos()))
					}
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					declared = append(declared, Reason(s))
				}
			}
		}
	}
	got := slices.Sorted(slices.Values(Reasons()))
	if slices.Sort(declared); !slices.Equal(got, declared) {
		t.Errorf("Reasons() = %q, want every declared Reason %q", got, declared)
	}
}

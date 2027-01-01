package dump

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/scheduler/v3"
)

// settle leaves success, a standing failure and any failure under a live
// context as they are, and turns every other failure under an ended context
// into killed or timeout, with no other detail and no cause.
func TestSettle(t *testing.T) {
	cause := errors.New("cause")
	plain := Result{Reason: reasonOther, Detail: "stat temp file: a filesystem error", cause: cause}
	renameFailed := &filesafe.WriteError{Phase: filesafe.PhaseRename}
	for _, tt := range []struct {
		ctxErr error
		r      Result
		want   Result
		name   string
	}{
		{name: "live plain", r: plain, want: plain},
		{name: "live context error as a stage's own", r: Result{Reason: reasonOther, Detail: "psql: context canceled"}, want: Result{Reason: reasonOther, Detail: "psql: context canceled"}},
		{name: "stopped plain", ctxErr: context.Canceled, r: plain, want: Result{Reason: reasonKilled, Detail: "killed"}},
		{name: "deadline plain", ctxErr: context.DeadlineExceeded, r: plain, want: Result{Reason: reasonTimeout, Detail: "timeout"}},
		{name: "stopped mkdir_failed", ctxErr: context.Canceled, r: Result{Reason: reasonMkdirFailed, Detail: "DUMP_DIR: x"}, want: Result{Reason: reasonKilled, Detail: "killed"}},
		{name: "stopped ok", ctxErr: context.Canceled, r: Result{Reason: ReasonOK, Detail: "ok (3 bytes)", Bytes: 3, owner: 7}, want: Result{Reason: ReasonOK, Detail: "ok (3 bytes)", Bytes: 3, owner: 7}},
		{name: "stopped standing", ctxErr: context.Canceled, r: Result{Reason: ReasonPGError, Detail: "dump failed: x", cause: cause, stands: true}, want: Result{Reason: ReasonPGError, Detail: "dump failed: x", cause: cause, stands: true}},
		{name: "deadline survivor", ctxErr: context.DeadlineExceeded, r: survivedResult("pg_dump", cause), want: survivedResult("pg_dump", cause)},
		{name: "stopped failed rename", ctxErr: context.Canceled, r: commitFailed(renameFailed), want: commitFailed(renameFailed)},
		{name: "stopped failed sync", ctxErr: context.Canceled, r: commitFailed(&filesafe.WriteError{Phase: filesafe.PhaseTempSync}), want: Result{Reason: reasonKilled, Detail: "killed"}},
		{name: "stopped leaf refusal", ctxErr: context.Canceled, r: createFailed(filesafe.ErrSymlinkTarget), want: createFailed(filesafe.ErrSymlinkTarget)},
		{name: "stopped temp name collision", ctxErr: context.Canceled, r: createFailed(fmt.Errorf("%w: %w", &filesafe.WriteError{Phase: filesafe.PhaseTempCreate}, syscall.EEXIST)), want: Result{Reason: reasonKilled, Detail: "killed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := settle(tt.ctxErr, &tt.r)
			if got.Reason != tt.want.Reason || got.Detail != tt.want.Detail || got.Bytes != tt.want.Bytes || got.owner != tt.want.owner ||
				got.stands != tt.want.stands || !errors.Is(got.cause, tt.want.cause) || (got.cause == nil) != (tt.want.cause == nil) {
				t.Errorf("settle = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestProbeResult(t *testing.T) {
	boundary := errors.New("dial tcp: connection refused")
	tls := errors.New("psql probe: the TLS connection setup failed (check the PGSSL settings and their files)")
	survived := fmt.Errorf("psql probe: %w: %w", context.Canceled, scheduler.ErrGroupSurvived)
	for _, tt := range []struct {
		err    error
		want   Result
		name   string
		kind   FailKind
		failed bool
	}{
		{name: "connect", kind: FailConnect, err: boundary, failed: true, want: Result{Reason: reasonConnectError, Detail: "connect_error", cause: boundary, stands: true}},
		{name: "auth", kind: FailAuth, err: boundary, failed: true, want: Result{Reason: reasonAuthError, Detail: "auth_error", cause: boundary, stands: true}},
		{name: "version", kind: FailVersion, err: boundary, failed: true, want: Result{Reason: reasonVersionMismatch, Detail: "version_mismatch", cause: boundary, stands: true}},
		{name: "other", kind: FailOther, err: tls, failed: true, want: Result{Reason: reasonOther, Detail: tls.Error(), stands: true}},
		{name: "unclassified", err: boundary, failed: true, want: Result{Reason: reasonOther, Detail: boundary.Error()}},
		{name: "survivor", kind: FailAuth, err: survived, failed: true, want: survivedResult("psql", survived)},
		{name: "passed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, failed := probeResult(tt.kind, tt.err)
			if failed != tt.failed || got.Reason != tt.want.Reason || got.Detail != tt.want.Detail || got.stands != tt.want.stands || !errors.Is(got.cause, tt.want.cause) || (got.cause == nil) != (tt.want.cause == nil) {
				t.Errorf("probeResult = (%+v, %v), want (%+v, %v)", got, failed, tt.want, tt.failed)
			}
		})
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

package obs

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/slogx/capture"
)

func TestDirWritable(t *testing.T) {
	t.Run("writable directory returns nil", func(t *testing.T) {
		if err := dirWritable(t.Context(), t.TempDir()); err != nil {
			t.Errorf("dirWritable(tempdir) = %v, want nil", err)
		}
	})

	t.Run("missing directory returns an error", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		if err := dirWritable(t.Context(), missing); err == nil {
			t.Errorf("dirWritable(%q) = nil, want an error for a missing directory", missing)
		}
	})

	// The probe leaves nothing behind on the happy path; asserted by reading
	// the directory rather than globbing a probe name, since the name is now
	// filesafe's temp shape.
	t.Run("probe file is removed after a successful check", func(t *testing.T) {
		dir := t.TempDir()
		if err := dirWritable(t.Context(), dir); err != nil {
			t.Fatalf("dirWritable: %v", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir: %v", err)
		}
		if len(entries) != 0 {
			t.Errorf("dirWritable left %d entr(ies) behind: %v", len(entries), entries)
		}
	})

	// The error names the stage so the log distinguishes "cannot create"
	// from the teardown stages below it.
	t.Run("unwritable directory fails and names the stage", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permissions")
		}
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatalf("setup: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		err := dirWritable(t.Context(), dir)
		if err == nil {
			t.Fatal("dirWritable(read-only dir) = nil, want an error")
		}
		if !strings.Contains(err.Error(), filesafe.ProbePhaseCreate.String()) {
			t.Errorf("dirWritable() error = %v, want it to name the %q stage",
				err, filesafe.ProbePhaseCreate)
		}
		if strings.Contains(err.Error(), "not attempted") {
			t.Errorf("dirWritable() error = %v, a real refusal must not be reported as an unattempted probe", err)
		}
	})
}

// A filesystem that widens the probe's owner-only mode (an inherited ACL) must
// read as that, not as a generic write failure, so the operator fixes the
// volume rather than its permissions.
func TestProbeVerdictNamesAModeTheFilesystemWidened(t *testing.T) {
	res := filesafe.ProbeResult{
		Dir:   "/dumps",
		Phase: filesafe.ProbePhaseCreate,
		Err:   fmt.Errorf("%w: /dumps/.atomicfile-1.tmp: asked for 0600, filesystem stored 0670", filesafe.ErrModeNotStored),
	}
	err := probeVerdict(res)
	if !errors.Is(err, filesafe.ErrModeNotStored) {
		t.Fatalf("probeVerdict(mode not stored) = %v, want it to wrap ErrModeNotStored", err)
	}
	if !strings.Contains(err.Error(), "owner-only (0600)") || !strings.Contains(err.Error(), "ACL") {
		t.Errorf("probeVerdict(mode not stored) = %q, want it to name the owner-only mode and the ACL remedy", err)
	}
}

// An unusable DUMP_DIR that passes the ".." check is named by its setting and
// the failed stage, never by its path or an os error that quotes it.
func TestPreflightNeverNamesAnUnusableDumpDir(t *testing.T) {
	const canary = "pgad-dir-canary"
	t.Run("write_probe", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), canary)
		if err := os.WriteFile(dir, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		err := dirWritable(t.Context(), dir)
		if err == nil {
			t.Fatal("dirWritable(a regular file) = nil, want an error")
		}
		if !strings.Contains(err.Error(), "DUMP_DIR") || !strings.Contains(err.Error(), filesafe.ProbePhaseCreate.String()) {
			t.Errorf("dirWritable() = %q, want it to name DUMP_DIR and the %q stage", err, filesafe.ProbePhaseCreate)
		}
		if strings.Contains(err.Error(), canary) {
			t.Errorf("dirWritable() = %q carries the DUMP_DIR path", err)
		}
	})
	t.Run("mode_not_stored", func(t *testing.T) {
		err := probeVerdict(filesafe.ProbeResult{
			Dir: "/" + canary, Name: canary + ".tmp", Phase: filesafe.ProbePhaseCreate,
			Err: fmt.Errorf("%w: /%s/x.tmp", filesafe.ErrModeNotStored, canary),
		})
		if err == nil || !strings.Contains(err.Error(), "DUMP_DIR") || strings.Contains(err.Error(), canary) {
			t.Errorf("probeVerdict(mode not stored) = %v, want it to name DUMP_DIR and not its path", err)
		}
	})
	t.Run("remove_warning", func(t *testing.T) {
		rec := capture.Default(t)
		err := probeVerdict(filesafe.ProbeResult{
			Dir: "/" + canary, Name: canary + ".tmp", Phase: filesafe.ProbePhaseRemove,
			Err: &os.PathError{Op: "remove", Path: "/" + canary + "/x.tmp", Err: errors.New("denied")},
		})
		if err != nil {
			t.Errorf("probeVerdict(remove failed) = %v, want nil (a warning only)", err)
		}
		if rec.Len() != 1 || !rec.HasAttr("writability probe", "setting", "DUMP_DIR") {
			t.Errorf("records = %v, want one warning with setting=DUMP_DIR", rec.Messages())
		}
		for _, r := range rec.Records() {
			r.Attrs(func(a slog.Attr) bool {
				if strings.Contains(a.Value.String(), canary) {
					t.Errorf("warning attr %s=%q carries the DUMP_DIR path", a.Key, a.Value)
				}
				return true
			})
		}
	})
}

// The preflight's probe file must be a name the app's own stale-temp sweep
// reclaims (filesafe.TempName/IsPackageTemp), unlike the retired
// ".pg-autodump-writable-*" name, which the sweep never recognized. The
// reclaim half is pinned in internal/dump
// (TestReclaimOrphansReapsRootProbeLeftovers).
func TestDirWritableProbeNameIsReclaimable(t *testing.T) {
	name := filesafe.TempName()
	if !filesafe.IsPackageTemp(name) {
		t.Fatalf("filesafe.TempName() = %q, which its own sweep does not recognise", name)
	}
	if filesafe.IsPackageTemp(".pg-autodump-writable-123") {
		t.Error("the retired app-owned probe name is reclaimable after all; the leak this adoption fixes was not real")
	}
}

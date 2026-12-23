package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/envx/v3"
)

func envFunc(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

// mustLoad fails the test on a fatal Load error.
func mustLoad(t *testing.T, m map[string]string) (Config, []Warning) {
	t.Helper()
	cfg, warns, err := Load(envFunc(m))
	if err != nil {
		t.Fatalf("Load returned an unexpected error: %v", err)
	}
	return cfg, warns
}

func TestLoadDefaults(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u"})
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if cfg.ListenAddr != defaultListenAddr || cfg.DumpDir != defaultDumpDir || cfg.PGPassFile != defaultPGPassFile {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	// The default port is documented, published in the example compose file
	// and named by scrape and probe targets; moving it is a breaking change.
	if cfg.ListenAddr != ":9472" {
		t.Fatalf("default LISTEN_ADDR = %q, want :9472", cfg.ListenAddr)
	}
	if cfg.DumpTimeout != defaultDumpTimeout || cfg.DumpConcurrency != defaultConcurrency {
		t.Fatalf("numeric defaults not applied: %+v", cfg)
	}
	if cfg.DumpKeep != defaultDumpKeep || cfg.DumpInterval != DefaultDumpInterval {
		t.Fatalf("keep/interval defaults not applied: %+v", cfg)
	}
	if cfg.ShutdownTimeout <= cfg.DumpTimeout {
		t.Fatalf("ShutdownTimeout %s must exceed DumpTimeout %s", cfg.ShutdownTimeout, cfg.DumpTimeout)
	}
	if !cfg.AuthToken.IsZero() {
		t.Fatalf("AuthToken should default empty")
	}
}

func TestLoadEmptyEnvAllDefaults(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{})
	if len(warns) != 0 {
		t.Fatalf("empty env should produce no warnings, got %v", warns)
	}
	if cfg.ListenAddr != defaultListenAddr || cfg.DumpDir != defaultDumpDir ||
		cfg.PGPassFile != defaultPGPassFile || cfg.DumpTimeout != defaultDumpTimeout ||
		cfg.DumpConcurrency != defaultConcurrency || cfg.DumpInterval != DefaultDumpInterval ||
		cfg.DumpKeep != defaultDumpKeep || cfg.FreeKBWarn != defaultFreeKBWarn {
		t.Fatalf("empty env did not yield all defaults: %+v", cfg)
	}
	if len(cfg.Specs) != 0 {
		t.Fatalf("expected no specs with empty env, got %d", len(cfg.Specs))
	}
}

func TestLoadNoSecretFields(t *testing.T) {
	// PGPASSWORD must never be read into Config (it is libpq-owned).
	cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "PGPASSWORD": "s3cr3t"})
	for _, v := range []string{cfg.ListenAddr, cfg.DumpDir, cfg.PGPassFile, cfg.AuthToken.Reveal()} {
		if v == "s3cr3t" {
			t.Fatal("PGPASSWORD leaked into a Config field")
		}
	}
}

// A DUMP_DIR with a ".." component is fatal: startup must not silently relocate backups.
func TestLoadDumpDirTraversalIsFatal(t *testing.T) {
	for _, dir := range []string{"/dumps/../etc", "..", "/dumps/..", "../dumps"} {
		cfg, warns, err := Load(envFunc(map[string]string{"DUMP_DIR": dir}))
		if err == nil {
			t.Fatalf("DUMP_DIR=%q must return a fatal error; got nil (cfg %+v, warns %v)", dir, cfg, warns)
		}
		if !strings.Contains(err.Error(), "DUMP_DIR") {
			t.Fatalf("error %q should name DUMP_DIR", err)
		}
	}
}

// The traversal check matches ".." as a full path COMPONENT, not a substring.
func TestLoadDumpDirDotsInsideNameIsLegal(t *testing.T) {
	for _, dir := range []string{"/dumps/a..b", "/du..mps", "/dumps/v1..2/pg"} {
		cfg, warns, err := Load(envFunc(map[string]string{"DUMP_DIR": dir}))
		if err != nil {
			t.Fatalf("DUMP_DIR=%q should be legal, got fatal error %v", dir, err)
		}
		if cfg.DumpDir != dir {
			t.Errorf("DUMP_DIR=%q: DumpDir = %q, want it passed through", dir, cfg.DumpDir)
		}
		if len(warns) != 0 {
			t.Errorf("DUMP_DIR=%q: want no warnings, got %v", dir, warns)
		}
	}
}

// A control character in one DB_SPECS token does not abort startup; it becomes an Invalid spec.
func TestLoadControlCharSpecIsPerSpec(t *testing.T) {
	cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "good-host:db:user h:db:u\x01"})
	if len(cfg.Specs) != 2 {
		t.Fatalf("expected 2 specs (1 valid, 1 invalid), got %d", len(cfg.Specs))
	}
	if cfg.Specs[0].Invalid != "" {
		t.Fatalf("first spec should be valid, got invalid: %q", cfg.Specs[0].Invalid)
	}
	if cfg.Specs[1].Invalid == "" {
		t.Fatal("control-char spec should be marked Invalid")
	}
}

func TestLoadEmptySpecsNotFatal(t *testing.T) {
	cfg, _ := mustLoad(t, map[string]string{})
	if len(cfg.Specs) != 0 {
		t.Fatalf("expected no specs, got %d", len(cfg.Specs))
	}
}

func TestLoadClampsAndWarns(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{
		"DB_SPECS":         "h:db:u",
		"DUMP_TIMEOUT":     "3",
		"DUMP_CONCURRENCY": "abc",
	})
	if cfg.DumpTimeout != minDumpTimeout {
		t.Fatalf("DumpTimeout = %s, want clamped to %s", cfg.DumpTimeout, minDumpTimeout)
	}
	if cfg.DumpConcurrency != defaultConcurrency {
		t.Fatalf("bad DUMP_CONCURRENCY should fall back to default")
	}
	if len(warns) < 2 {
		t.Fatalf("expected warnings for clamp and bad concurrency, got %v", warns)
	}
}

func TestLoadDumpInterval(t *testing.T) {
	// main gates the ticker on DumpInterval > 0; the default must stay positive.
	def, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u"})
	if def.DumpInterval != DefaultDumpInterval {
		t.Fatalf("default DumpInterval = %s, want %s", def.DumpInterval, DefaultDumpInterval)
	}
	if def.DumpInterval <= 0 {
		t.Fatalf("default DumpInterval = %s, want a positive interval (the built-in timer must be on by default)",
			def.DumpInterval)
	}

	cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_INTERVAL": "6h"})
	if cfg.DumpInterval != 6*time.Hour {
		t.Fatalf("DumpInterval = %s, want 6h", cfg.DumpInterval)
	}

	for _, off := range []string{"off", "disabled", "0", "0s", "OFF"} {
		got, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_INTERVAL": off})
		if got.DumpInterval != 0 {
			t.Fatalf("DUMP_INTERVAL=%q: DumpInterval = %s, want 0 (disabled)", off, got.DumpInterval)
		}
		if len(warns) != 0 {
			t.Fatalf("DUMP_INTERVAL=%q: want no warnings (silent disable), got %v", off, warns)
		}
	}
}

func TestLoadDumpKeep(t *testing.T) {
	def, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u"})
	if def.DumpKeep != defaultDumpKeep {
		t.Fatalf("default DumpKeep = %d, want %d", def.DumpKeep, defaultDumpKeep)
	}

	cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_KEEP": "5"})
	if cfg.DumpKeep != 5 {
		t.Fatalf("DumpKeep = %d, want 5", cfg.DumpKeep)
	}

	for _, bad := range []string{"", "   ", "\t", " bad ", "0", "-1", "two", "1.5", "30d", "99999999999999999999"} {
		_, _, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "DUMP_KEEP": bad}))
		if err == nil || !strings.Contains(err.Error(), "DUMP_KEEP is not a positive integer, so pg-autodump refuses to start") {
			t.Errorf("DUMP_KEEP=%q: err = %v, want the start refused", bad, err)
		}
		if trimmed := strings.TrimSpace(bad); err != nil && trimmed != "" && strings.Contains(err.Error(), trimmed) {
			t.Errorf("DUMP_KEEP=%q: err = %v names the value", bad, err)
		}
	}
	for value, want := range map[string]int{"+30": 30, "0030": 30, " 3 ": 3} {
		if cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_KEEP": value}); cfg.DumpKeep != want {
			t.Errorf("DUMP_KEEP=%q: DumpKeep = %d, want %d", value, cfg.DumpKeep, want)
		}
	}
}

// Load(nil) reads the process environment, where a DUMP_KEEP set to an empty
// string stops the start like any other blank value, a valid one is used and
// an absent one keeps the default. os.Getenv cannot tell set-empty from
// absent, so the test sets each case itself, and it sets or unsets the other
// settings that could stop the start.
func TestLoadNilReadsDumpKeepFromTheProcess(t *testing.T) {
	t.Setenv("DB_SPECS", "h:db:u")
	t.Setenv("DUMP_DIR", t.TempDir())
	for _, k := range []string{"AUTH_TOKEN", "AUTH_TOKEN_FILE"} {
		t.Setenv(k, "") // so the original value is restored at the end
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DUMP_KEEP", "4")
	if cfg, _, err := Load(nil); err != nil || cfg.DumpKeep != 4 {
		t.Errorf("DUMP_KEEP=4 in the process: DumpKeep %d, err %v; want 4 and no error", cfg.DumpKeep, err)
	}
	t.Setenv("DUMP_KEEP", "")
	if _, _, err := Load(nil); err == nil || !strings.Contains(err.Error(), "DUMP_KEEP is not a positive integer") {
		t.Errorf("DUMP_KEEP set empty in the process: err = %v, want the start refused", err)
	}
	if err := os.Unsetenv("DUMP_KEEP"); err != nil {
		t.Fatal(err)
	}
	if cfg, _, err := Load(nil); err != nil || cfg.DumpKeep != defaultDumpKeep {
		t.Errorf("DUMP_KEEP absent from the process: DumpKeep %d, err %v; want %d and no error", cfg.DumpKeep, err, defaultDumpKeep)
	}
}

// The longest DUMP_TIMEOUT, 9223372021 seconds, is used with its shutdown
// default; one second more falls back to the defaults with one warning, never
// a wrapped negative timeout.
func TestLoadDumpTimeoutAtItsLimit(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": "9223372021"})
	if want := 9223372021 * time.Second; cfg.DumpTimeout != want || cfg.ShutdownTimeout != want+15*time.Second || len(warns) != 0 {
		t.Errorf("DUMP_TIMEOUT=9223372021: %s, shutdown %s, warnings %v, want %s, %s and none", cfg.DumpTimeout, cfg.ShutdownTimeout, warns, want, want+15*time.Second)
	}
	cfg, warns = mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": "9223372022"})
	if cfg.DumpTimeout != 300*time.Second || cfg.ShutdownTimeout != 315*time.Second {
		t.Errorf("DUMP_TIMEOUT=9223372022: %s, shutdown %s, want 5m0s and 5m15s", cfg.DumpTimeout, cfg.ShutdownTimeout)
	}
	want := Warning("DUMP_TIMEOUT is above the longest supported, 9223372021 seconds, so the default 5m0s is used")
	if len(warns) != 1 || warns[0] != want {
		t.Errorf("warnings = %q, want exactly [%q]", warns, want)
	}
}

func TestLoadValidConcurrencyPassesThrough(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_CONCURRENCY": "4"})
	if cfg.DumpConcurrency != 4 {
		t.Fatalf("DumpConcurrency = %d, want 4 (valid value must pass through)", cfg.DumpConcurrency)
	}
	if len(warns) != 0 {
		t.Fatalf("valid DUMP_CONCURRENCY should produce no warnings, got %v", warns)
	}
}

// DUMP_CONCURRENCY=1 is the exact lower boundary and must be valid.
func TestLoadConcurrencyBoundaryOneIsValid(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_CONCURRENCY": "1"})
	if cfg.DumpConcurrency != 1 {
		t.Fatalf("DumpConcurrency = %d, want 1 (the boundary value is valid)", cfg.DumpConcurrency)
	}
	if len(warns) != 0 {
		t.Fatalf("DUMP_CONCURRENCY=1 should produce no warnings, got %v", warns)
	}
}

// DUMP_KEEP=1 is the exact lower boundary: it selects the single-stable-file scheme and is valid.
func TestLoadKeepBoundaryOneIsValid(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_KEEP": "1"})
	if cfg.DumpKeep != 1 {
		t.Fatalf("DumpKeep = %d, want 1 (the boundary value is valid)", cfg.DumpKeep)
	}
	if len(warns) != 0 {
		t.Fatalf("DUMP_KEEP=1 should produce no warnings, got %v", warns)
	}
}

func TestLoadFreeKBInvalidFallsBack(t *testing.T) {
	for _, bad := range []string{"abc", "-1", "1.5"} {
		cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_FREE_KB_WARN": bad})
		if cfg.FreeKBWarn != defaultFreeKBWarn {
			t.Errorf("DUMP_FREE_KB_WARN=%q: FreeKBWarn = %d, want default %d", bad, cfg.FreeKBWarn, defaultFreeKBWarn)
		}
		if len(warns) == 0 {
			t.Errorf("DUMP_FREE_KB_WARN=%q: expected a warning, got none", bad)
		}
	}
}

func TestLoadFreeKBZeroDisablesAndValidPassesThrough(t *testing.T) {
	zero, zwarns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_FREE_KB_WARN": "0"})
	if zero.FreeKBWarn != 0 {
		t.Errorf("DUMP_FREE_KB_WARN=0: FreeKBWarn = %d, want 0 (disabled)", zero.FreeKBWarn)
	}
	if len(zwarns) != 0 {
		t.Errorf("DUMP_FREE_KB_WARN=0: want no warnings, got %v", zwarns)
	}

	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_FREE_KB_WARN": "2048"})
	if cfg.FreeKBWarn != 2048 {
		t.Errorf("DUMP_FREE_KB_WARN=2048: FreeKBWarn = %d, want 2048", cfg.FreeKBWarn)
	}
	if len(warns) != 0 {
		t.Errorf("DUMP_FREE_KB_WARN=2048: want no warnings, got %v", warns)
	}
}

func TestLoadShutdownTimeout(t *testing.T) {
	def, dwarns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u"})
	if def.ShutdownTimeout != def.DumpTimeout+15*time.Second {
		t.Errorf("default ShutdownTimeout = %s, want DumpTimeout+15s = %s", def.ShutdownTimeout, def.DumpTimeout+15*time.Second)
	}
	if len(dwarns) != 0 {
		t.Errorf("default ShutdownTimeout: want no warnings, got %v", dwarns)
	}

	bad, bwarns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "SHUTDOWN_TIMEOUT": "nope"})
	if bad.ShutdownTimeout != bad.DumpTimeout+15*time.Second {
		t.Errorf("invalid SHUTDOWN_TIMEOUT: ShutdownTimeout = %s, want derived %s", bad.ShutdownTimeout, bad.DumpTimeout+15*time.Second)
	}
	if len(bwarns) == 0 {
		t.Error("invalid SHUTDOWN_TIMEOUT: expected a warning, got none")
	}

	ok, owarns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "SHUTDOWN_TIMEOUT": "600s"})
	if ok.ShutdownTimeout != 600*time.Second {
		t.Errorf("valid SHUTDOWN_TIMEOUT=600s: ShutdownTimeout = %s, want 600s", ok.ShutdownTimeout)
	}
	if len(owarns) != 0 {
		t.Errorf("valid SHUTDOWN_TIMEOUT=600s: want no warnings, got %v", owarns)
	}

	low, lwarns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": "300", "SHUTDOWN_TIMEOUT": "30s"})
	if low.ShutdownTimeout != 30*time.Second {
		t.Errorf("below-timeout SHUTDOWN_TIMEOUT=30s: ShutdownTimeout = %s, want 30s (value still honored)", low.ShutdownTimeout)
	}
	if len(lwarns) == 0 {
		t.Error("below-timeout SHUTDOWN_TIMEOUT: expected a warning that an in-flight dump may be killed")
	}
}

// A traversing DUMP_DIR names the one-based position of its ".." component,
// counting the path's non-empty components, so the operator finds it unseen.
func TestLoadDumpDirTraversalNamesTheComponent(t *testing.T) {
	for dir, want := range map[string]string{"/dumps/../etc": "component 2", "..": "component 1", "/a/b//c/..": "component 4"} {
		_, _, err := Load(envFunc(map[string]string{"DUMP_DIR": dir}))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("DUMP_DIR=%q: err = %v, want it to name %q", dir, err, want)
		}
	}
}

// The DUMP_FREE_KB_WARN warning asks for the form IntStrict accepts, an
// integer, since a fraction such as 1.5 is refused too.
func TestLoadFreeKBWarningAsksForAnInteger(t *testing.T) {
	_, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_FREE_KB_WARN": "1.5"})
	if len(warns) != 1 || !strings.Contains(string(warns[0]), "non-negative integer of KB") {
		t.Errorf("DUMP_FREE_KB_WARN=1.5 warnings = %q, want one asking for a non-negative integer of KB", warns)
	}
}

// A SHUTDOWN_TIMEOUT below DUMP_TIMEOUT is honoured, and its warning says so
// and what it should be.
func TestLoadShortShutdownTimeoutWarningSaysItIsUsed(t *testing.T) {
	_, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": "300", "SHUTDOWN_TIMEOUT": "30s"})
	if len(warns) != 1 {
		t.Fatalf("warnings = %q, want one", warns)
	}
	for _, want := range []string{"is used", "at least DUMP_TIMEOUT"} {
		if !strings.Contains(string(warns[0]), want) {
			t.Errorf("warning = %q, want it to say %q", warns[0], want)
		}
	}
}

// SHUTDOWN_TIMEOUT is a Go duration; a bare integer is not accepted as a compatibility fallback.
func TestLoadShutdownTimeoutRejectsBareInteger(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "SHUTDOWN_TIMEOUT": "30"})
	if cfg.ShutdownTimeout != cfg.DumpTimeout+15*time.Second {
		t.Errorf("SHUTDOWN_TIMEOUT=30 (unitless): ShutdownTimeout = %s, want derived %s (a bare integer is not a duration)", cfg.ShutdownTimeout, cfg.DumpTimeout+15*time.Second)
	}
	if len(warns) == 0 {
		t.Error("SHUTDOWN_TIMEOUT=30 (unitless): expected a warning that the value is not a positive duration, got none")
	}
}

func TestLoadDumpTimeout(t *testing.T) {
	// The default must clear the same minimum the loader enforces on operator input.
	def, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u"})
	if def.DumpTimeout < minDumpTimeout {
		t.Errorf("default DumpTimeout = %s, want at least minDumpTimeout %s", def.DumpTimeout, minDumpTimeout)
	}

	for _, bad := range []string{"abc", "0", "-5"} {
		cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": bad})
		if cfg.DumpTimeout != defaultDumpTimeout {
			t.Errorf("DUMP_TIMEOUT=%q: DumpTimeout = %s, want default %s", bad, cfg.DumpTimeout, defaultDumpTimeout)
		}
		if len(warns) == 0 {
			t.Errorf("DUMP_TIMEOUT=%q: expected a warning, got none", bad)
		}
	}

	boundary, bwarns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": "10"})
	if boundary.DumpTimeout != minDumpTimeout {
		t.Errorf("DUMP_TIMEOUT=10: DumpTimeout = %s, want minDumpTimeout %s (boundary, not clamped)", boundary.DumpTimeout, minDumpTimeout)
	}
	if len(bwarns) != 0 {
		t.Errorf("DUMP_TIMEOUT=10 (at minimum): want no warnings, got %v", bwarns)
	}

	ok, owarns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": "600"})
	if ok.DumpTimeout != 600*time.Second {
		t.Errorf("DUMP_TIMEOUT=600: DumpTimeout = %s, want 600s", ok.DumpTimeout)
	}
	if len(owarns) != 0 {
		t.Errorf("DUMP_TIMEOUT=600: want no warnings, got %v", owarns)
	}
}

func TestLoadDumpIntervalInvalidFallsBack(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_INTERVAL": "notaduration"})
	if cfg.DumpInterval != DefaultDumpInterval {
		t.Errorf("DUMP_INTERVAL=notaduration: DumpInterval = %s, want default %s", cfg.DumpInterval, DefaultDumpInterval)
	}
	if len(warns) == 0 {
		t.Error("DUMP_INTERVAL=notaduration: expected a warning, got none")
	}
}

// A parseable NEGATIVE duration disables the timer (returns 0) and must warn.
func TestLoadDumpIntervalNegativeDisablesWithWarning(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_INTERVAL": "-5m"})
	if cfg.DumpInterval != 0 {
		t.Fatalf("DUMP_INTERVAL=-5m: DumpInterval = %s, want 0 (negative disables the built-in timer)", cfg.DumpInterval)
	}
	if len(warns) == 0 {
		t.Fatal("DUMP_INTERVAL=-5m: expected a warning that the value is negative, got none")
	}
}

func TestLoadDumpDirValidPassesThrough(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_DIR": "/custom/dumps"})
	if cfg.DumpDir != "/custom/dumps" {
		t.Errorf("DUMP_DIR=/custom/dumps: DumpDir = %q, want /custom/dumps", cfg.DumpDir)
	}
	if len(warns) != 0 {
		t.Errorf("valid DUMP_DIR: want no warnings, got %v", warns)
	}
}

func TestLoadCustomListenAddrAndPGPassFile(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{
		"DB_SPECS":    "h:db:u",
		"LISTEN_ADDR": "127.0.0.1:5555",
		"PGPASSFILE":  "/etc/custom/.pgpass",
	})
	if cfg.ListenAddr != "127.0.0.1:5555" {
		t.Errorf("LISTEN_ADDR: ListenAddr = %q, want 127.0.0.1:5555", cfg.ListenAddr)
	}
	if cfg.PGPassFile != "/etc/custom/.pgpass" {
		t.Errorf("PGPASSFILE: PGPassFile = %q, want /etc/custom/.pgpass", cfg.PGPassFile)
	}
	if len(warns) != 0 {
		t.Errorf("custom addr/pgpass: want no warnings, got %v", warns)
	}
}

func TestLoadPositiveIntWarningNamesVariable(t *testing.T) {
	_, cw := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_CONCURRENCY": "bad"})
	wantC := Warning(`DUMP_CONCURRENCY is not a positive integer, so the default 2 is used`)
	if len(cw) != 1 || cw[0] != wantC {
		t.Errorf("DUMP_CONCURRENCY=bad warnings = %v, want exactly [%q]", cw, wantC)
	}
}

func TestLoadShutdownTimeoutZeroFallsBackToDerived(t *testing.T) {
	// SHUTDOWN_TIMEOUT="0s" is non-positive and must fall back to the derived budget.
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "SHUTDOWN_TIMEOUT": "0s"})
	if cfg.ShutdownTimeout != cfg.DumpTimeout+15*time.Second {
		t.Errorf("SHUTDOWN_TIMEOUT=0s: ShutdownTimeout = %s, want derived %s", cfg.ShutdownTimeout, cfg.DumpTimeout+15*time.Second)
	}
	if len(warns) == 0 {
		t.Error("SHUTDOWN_TIMEOUT=0s: expected a warning that the value is not a positive duration, got none")
	}
}

func TestLoadShutdownTimeoutEqualToTimeoutNoWarning(t *testing.T) {
	// The "below DUMP_TIMEOUT" warning must fire only when the budget is STRICTLY less.
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": "300", "SHUTDOWN_TIMEOUT": "300s"})
	if cfg.ShutdownTimeout != 300*time.Second {
		t.Errorf("SHUTDOWN_TIMEOUT=300s (== DUMP_TIMEOUT): ShutdownTimeout = %s, want 300s", cfg.ShutdownTimeout)
	}
	if len(warns) != 0 {
		t.Errorf("SHUTDOWN_TIMEOUT == DUMP_TIMEOUT: want no warnings, got %v", warns)
	}
}

// envx.Source trims typed values before parsing; a whitespace-only value reads as UNSET (silent default, no warning).
func TestLoadTypedValuesTrimAndTreatBlankAsUnset(t *testing.T) {
	t.Run("whitespace-only is unset, silent", func(t *testing.T) {
		cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_TIMEOUT": "   ", "DUMP_CONCURRENCY": "\t"})
		if cfg.DumpTimeout != defaultDumpTimeout {
			t.Errorf("DumpTimeout = %s, want default %s", cfg.DumpTimeout, defaultDumpTimeout)
		}
		if cfg.DumpConcurrency != defaultConcurrency {
			t.Errorf("DumpConcurrency = %d, want default %d", cfg.DumpConcurrency, defaultConcurrency)
		}
		if len(warns) != 0 {
			t.Errorf("whitespace-only values must read as unset without warnings, got %v", warns)
		}
	})
	t.Run("surrounding whitespace is trimmed, value honored", func(t *testing.T) {
		cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_KEEP": " 3 "})
		if cfg.DumpKeep != 3 {
			t.Errorf("DumpKeep = %d, want 3 (typed parse trims)", cfg.DumpKeep)
		}
		if len(warns) != 0 {
			t.Errorf("want no warnings for a trimmed valid value, got %v", warns)
		}
	})
	t.Run("padded malformed value still warns", func(t *testing.T) {
		_, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "DUMP_CONCURRENCY": " bad "})
		want := Warning(`DUMP_CONCURRENCY is not a positive integer, so the default 2 is used`)
		if len(warns) != 1 || warns[0] != want {
			t.Errorf("warnings = %v, want exactly [%q]", warns, want)
		}
	})
}

func TestLoadAllowedHosts(t *testing.T) {
	cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "ALLOWED_HOSTS": "pg-autodump,192.0.2.7", "LISTEN_ADDR": " :9500 "})
	if cfg.AllowedHosts != "pg-autodump,192.0.2.7" {
		t.Errorf("AllowedHosts = %q, want the value as set", cfg.AllowedHosts)
	}
	if cfg.ListenAddr != ":9500" {
		t.Errorf("ListenAddr = %q, want the edge spaces cut", cfg.ListenAddr)
	}
}

// A malformed ALLOWED_HOSTS entry never fails Load: the listener drops it.
func TestLoadKeepsAMalformedAllowedHostsEntry(t *testing.T) {
	cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "ALLOWED_HOSTS": "http://pg-autodump/x,pg-autodump"})
	if cfg.AllowedHosts != "http://pg-autodump/x,pg-autodump" {
		t.Errorf("AllowedHosts = %q, want the value as set", cfg.AllowedHosts)
	}
	if len(warns) != 0 {
		t.Errorf("warnings = %v, want none", warns)
	}
}

// AUTH_TOKEN arrives through envx: AUTH_TOKEN_FILE wins over the variable,
// the token never prints, a blank or unreadable file stops the start, and a
// token outside token68 stops the start naming the setting it came from but
// not the value. A harmless process AUTH_TOKEN and
// AUTH_TOKEN_FILE prove Load reads only the injected lookup; failures print
// no token.
func TestLoadAuthToken(t *testing.T) {
	writeToken := func(t *testing.T, content string) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "token-path-marker")
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	t.Setenv("AUTH_TOKEN", "process-env-marker")
	t.Setenv("AUTH_TOKEN_FILE", writeToken(t, "process-file-marker\n"))
	t.Run("file wins and never prints", func(t *testing.T) {
		var logged bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })
		file := writeToken(t, "file-marker\n")
		cfg, warns := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": "inline-marker", "AUTH_TOKEN_FILE": file})
		if cfg.AuthToken.Reveal() != "file-marker" {
			t.Error("AuthToken is not the file's content without its line ending")
		}
		assertNoMarker(t, fmt.Sprintf("%v %+v", cfg.AuthToken, cfg))
		for _, w := range warns {
			assertNoMarker(t, string(w))
		}
		assertNoMarker(t, logged.String())
		// Both set: envx warns once that AUTH_TOKEN is ignored.
		var ignored int
		for line := range strings.Lines(logged.String()) {
			if fields := strings.Fields(line); slices.Contains(fields, "level=WARN") && slices.Contains(fields, "msg=envx.secret.key_ignored") {
				ignored++
			}
		}
		if ignored != 1 {
			t.Errorf("logged %d envx.secret.key_ignored warnings, want 1:\n%s", ignored, logged.String())
		}
	})
	t.Run("file only", func(t *testing.T) {
		cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN_FILE": writeToken(t, "from-file\n")})
		if cfg.AuthToken.Reveal() != "from-file" {
			t.Error("AuthToken is not the file's content without its line ending")
		}
	})
	t.Run("explicitly empty AUTH_TOKEN with a file", func(t *testing.T) {
		var logged bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })
		cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": "", "AUTH_TOKEN_FILE": writeToken(t, "from-file")})
		if cfg.AuthToken.Reveal() != "from-file" {
			t.Error("AuthToken is not the file's content")
		}
		// A set AUTH_TOKEN is ignored for the file even when it is empty.
		if !strings.Contains(logged.String(), "msg=envx.secret.key_ignored") {
			t.Errorf("no envx.secret.key_ignored warning for an empty AUTH_TOKEN beside AUTH_TOKEN_FILE:\n%s", logged.String())
		}
	})
	t.Run("inline only", func(t *testing.T) {
		cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": "inline-marker"})
		if cfg.AuthToken.Reveal() != "inline-marker" {
			t.Error("AuthToken is not the injected AUTH_TOKEN")
		}
	})
	// Only AUTH_TOKEN and AUTH_TOKEN_FILE both unset leave no token, whatever
	// the process environment holds.
	t.Run("no token, AUTH_TOKEN omitted", func(t *testing.T) {
		cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u"})
		if !cfg.AuthToken.IsZero() {
			t.Error("AuthToken is set, want no token from the injected lookup")
		}
	})
	// An empty AUTH_TOKEN no longer turns the trigger off: it stops the
	// start, and the error says how to keep the trigger off.
	t.Run("explicitly empty AUTH_TOKEN", func(t *testing.T) {
		cfg, _, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": ""}))
		if !errors.Is(err, envx.ErrBlankSecret) {
			t.Fatalf("Load() = %v, want envx.ErrBlankSecret", err)
		}
		if !strings.HasPrefix(err.Error(), "AUTH_TOKEN is set but blank (") {
			t.Errorf("Load() = %v, want the blank diagnosis first", err)
		}
		if !strings.Contains(err.Error(), "unset AUTH_TOKEN to keep the HTTP trigger off") {
			t.Errorf("Load() = %v, want the move that keeps the trigger off named", err)
		}
		if !cfg.AuthToken.IsZero() {
			t.Error("AuthToken is set after an empty AUTH_TOKEN")
		}
	})
	// Blank is envx's rule: empty, or only characters with the Unicode
	// White_Space or Default_Ignorable_Code_Point property. A value outside it
	// that is not token68 meets the token68 refusal instead. Each edge rune
	// alone, on each channel, reaches exactly one of the two refusals.
	for _, tc := range []struct {
		name  string
		value string
		blank bool
	}{
		{"U+3164 HANGUL FILLER", "\u3164", true},
		{"U+200B ZERO WIDTH SPACE", "\u200b", true},
		{"U+1680 OGHAM SPACE MARK", "\u1680", true},
		{"U+0600 ARABIC NUMBER SIGN", "\u0600", false},
		{"U+FFF9 INTERLINEAR ANNOTATION ANCHOR", "\ufff9", false},
	} {
		for _, setting := range []string{"AUTH_TOKEN", "AUTH_TOKEN_FILE"} {
			t.Run(tc.name+" alone in "+setting, func(t *testing.T) {
				env := map[string]string{"DB_SPECS": "h:db:u"}
				if setting == "AUTH_TOKEN_FILE" {
					env[setting] = writeToken(t, tc.value)
				} else {
					env[setting] = tc.value
				}
				cfg, _, err := Load(envFunc(env))
				want := "errTokenNotToken68"
				if tc.blank {
					want = "envx.ErrBlankSecret"
				}
				if errors.Is(err, envx.ErrBlankSecret) != tc.blank || errors.Is(err, errTokenNotToken68) == tc.blank {
					t.Fatalf("Load() = %v, want %s alone", err, want)
				}
				if inlineBlank := tc.blank && setting == "AUTH_TOKEN"; strings.HasPrefix(err.Error(), "AUTH_TOKEN is set but blank") != inlineBlank {
					t.Errorf("Load() = %v, want the inline blank diagnosis exactly when AUTH_TOKEN alone is blank", err)
				}
				if !cfg.AuthToken.IsZero() {
					t.Error("AuthToken is set after a refused token")
				}
			})
		}
	}
	// A blank AUTH_TOKEN_FILE read as unset would start without the file's
	// token: with the HTTP trigger off, or on the inline token.
	for _, path := range []string{"", "  \t"} {
		for _, envToken := range []string{"", "inline-marker"} {
			t.Run(fmt.Sprintf("blank file path %q with AUTH_TOKEN %q", path, envToken), func(t *testing.T) {
				env := map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN_FILE": path}
				if envToken != "" {
					env["AUTH_TOKEN"] = envToken
				}
				cfg, _, err := Load(envFunc(env))
				if !errors.Is(err, envx.ErrBlankSecretFilePath) {
					t.Fatalf("Load() = %v, want envx.ErrBlankSecretFilePath", err)
				}
				assertNamesBoth(t, err)
				assertNoMarker(t, err.Error())
				if !cfg.AuthToken.IsZero() {
					t.Error("AuthToken is set after a refused AUTH_TOKEN_FILE")
				}
			})
		}
	}
	// A missing file is a refusal, never no token or a fall back to the
	// working inline token, and its cause carries no path.
	t.Run("nonexistent file with an inline token", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "token-path-marker")
		cfg, warns, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": "inline-marker", "AUTH_TOKEN_FILE": missing}))
		if !errors.Is(err, envx.ErrSecretFileUnreadable) || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Load() = %v, want envx.ErrSecretFileUnreadable and fs.ErrNotExist", err)
		}
		if _, ok := errors.AsType[*fs.PathError](err); ok {
			t.Error("the error holds a *fs.PathError, which carries the path")
		}
		if !cfg.AuthToken.IsZero() {
			t.Error("AuthToken is set after an unreadable AUTH_TOKEN_FILE")
		}
		assertNamesBoth(t, err)
		assertNoMarker(t, err.Error())
		for _, w := range warns {
			assertNoMarker(t, string(w))
		}
	})
	// A file-only deployment whose file is missing or blank is a refusal,
	// never no token.
	t.Run("file only, nonexistent file", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "token-path-marker")
		cfg, _, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN_FILE": missing}))
		if !errors.Is(err, envx.ErrSecretFileUnreadable) || !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Load() = %v, want envx.ErrSecretFileUnreadable and ENOENT", err)
		}
		if !cfg.AuthToken.IsZero() {
			t.Error("AuthToken is set after an unreadable AUTH_TOKEN_FILE")
		}
		assertNoMarker(t, err.Error())
	})
	t.Run("inline, whitespace only", func(t *testing.T) {
		cfg, _, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": " \t "}))
		if !errors.Is(err, envx.ErrBlankSecret) {
			t.Fatalf("Load() = %v, want envx.ErrBlankSecret", err)
		}
		if !cfg.AuthToken.IsZero() {
			t.Error("AuthToken is set after a blank AUTH_TOKEN")
		}
	})
	t.Run("file only, whitespace-only file", func(t *testing.T) {
		cfg, _, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN_FILE": writeToken(t, " \t\n")}))
		if !errors.Is(err, envx.ErrBlankSecret) {
			t.Fatalf("Load() = %v, want envx.ErrBlankSecret", err)
		}
		if !cfg.AuthToken.IsZero() {
			t.Error("AuthToken is set after a blank AUTH_TOKEN_FILE")
		}
		assertNoMarker(t, err.Error())
	})
	// The file wins, so a refused file token names AUTH_TOKEN_FILE and says
	// it wins over AUTH_TOKEN: AUTH_TOKEN cannot override the file it names,
	// so editing AUTH_TOKEN never clears the refusal.
	t.Run("file token outside token68", func(t *testing.T) {
		file := writeToken(t, "file-marker \n")
		cfg, _, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": "inline-marker", "AUTH_TOKEN_FILE": file}))
		if !errors.Is(err, errTokenNotToken68) {
			t.Fatalf("Load() = %v, want errTokenNotToken68 for the AUTH_TOKEN_FILE contents", err)
		}
		names := settingNames(err)
		if !slices.Contains(names, "AUTH_TOKEN_FILE") || !slices.Contains(names, "AUTH_TOKEN") {
			t.Fatalf("Load() names %v, want AUTH_TOKEN_FILE and AUTH_TOKEN", names)
		}
		if msg := err.Error(); !strings.Contains(msg, "AUTH_TOKEN_FILE contents") || !strings.Contains(msg, "fix the token in the file: use one or more of A-Z, a-z, 0-9 and - . _ ~ + /, optionally followed by = signs, such as the output of openssl rand -hex 32") {
			t.Errorf("Load() = %v, want the file's contents named and the token68 fix told", err)
		}
		if !cfg.AuthToken.IsZero() {
			t.Error("AuthToken is set after a refused AUTH_TOKEN_FILE")
		}
		assertNoMarker(t, err.Error())
	})
	for name, token := range map[string]string{
		"trailing space":     "secret ",
		"control byte":       "sec\x01ret",
		"zero-width space":   "sec\u200bret",
		"invalid utf-8":      "sec\xffret",
		"inner space":        "sec ret",
		"tab inside":         "sec\tret",
		"punctuation":        "sec!ret",
		"quote":              `sec"ret`,
		"colon":              "sec:ret",
		"comma":              "sec,ret",
		"= before the end":   "sec=ret",
		"only =":             "==",
		"non-ascii letter":   "s\u00e9cret",
		"leading line break": "\nsecret",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": token}))
			if !errors.Is(err, errTokenNotToken68) {
				t.Fatalf("Load() = %v, want errTokenNotToken68 naming AUTH_TOKEN", err)
			}
			if names := settingNames(err); !slices.Contains(names, "AUTH_TOKEN") || slices.Contains(names, "AUTH_TOKEN_FILE") {
				t.Errorf("Load() names %v, want AUTH_TOKEN alone", names)
			}
			if !strings.Contains(err.Error(), "use one or more of A-Z, a-z, 0-9 and - . _ ~ + /, optionally followed by = signs, such as the output of openssl rand -hex 32") {
				t.Errorf("Load() = %v, want the token68 fix told", err)
			}
			if strings.Contains(err.Error(), "sec") {
				t.Error("the error quotes the token")
			}
		})
	}
	// Every token68 character is accepted, = only as trailing padding.
	for name, token := range map[string]string{
		"hex":                          "0123456789abcdef",
		"range boundaries and symbols": "AZaz09-._~+/",
		"padded":                       "c2VjcmV0==",
		"one character":                "x",
	} {
		t.Run("token68 "+name, func(t *testing.T) {
			cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": token})
			if cfg.AuthToken.Reveal() != token {
				t.Error("AuthToken is not the token68 AUTH_TOKEN as set")
			}
		})
	}
	// envx removes one trailing LF or CRLF from the file and nothing more,
	// and the check runs on what is left.
	for name, tc := range map[string]struct {
		content string
		ok      bool
	}{
		"file with one CRLF":         {"file-marker\r\n", true},
		"file with a bare CR":        {"file-marker\r", false},
		"file with two line endings": {"file-marker\n\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := Load(envFunc(map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN_FILE": writeToken(t, tc.content)}))
			if tc.ok {
				if err != nil || cfg.AuthToken.Reveal() != "file-marker" {
					t.Errorf("Load() error = %v, want the file's token without its line ending", err)
				}
				return
			}
			if !errors.Is(err, errTokenNotToken68) || !slices.Contains(settingNames(err), "AUTH_TOKEN_FILE") {
				t.Errorf("Load() = %v, want errTokenNotToken68 naming AUTH_TOKEN_FILE", err)
			}
			assertNoMarker(t, fmt.Sprint(err))
		})
	}
	// The file decides, so an AUTH_TOKEN outside token68 beside a valid file
	// never blocks the start.
	t.Run("token outside token68 beside a valid file", func(t *testing.T) {
		cfg, _ := mustLoad(t, map[string]string{"DB_SPECS": "h:db:u", "AUTH_TOKEN": "inline marker!", "AUTH_TOKEN_FILE": writeToken(t, "file-marker\n")})
		if cfg.AuthToken.Reveal() != "file-marker" {
			t.Error("AuthToken is not the file's token")
		}
	})
}

// settingNames returns the upper-case setting names err's text holds as whole
// words, so AUTH_TOKEN is not found inside AUTH_TOKEN_FILE.
func settingNames(err error) []string {
	return strings.FieldsFunc(err.Error(), func(r rune) bool {
		return (r < 'A' || r > 'Z') && r != '_'
	})
}

// assertNamesBoth checks a secret-file refusal names the token and its file
// setting as two words, as envx's error does.
func assertNamesBoth(t *testing.T, err error) {
	t.Helper()
	names := settingNames(err)
	if !slices.Contains(names, "AUTH_TOKEN") || !slices.Contains(names, "AUTH_TOKEN_FILE") {
		t.Errorf("Load() names %v, want both AUTH_TOKEN and AUTH_TOKEN_FILE", names)
	}
}

// assertNoMarker checks text holds no token value or token-file path.
func assertNoMarker(t *testing.T, text string) {
	t.Helper()
	for _, m := range []string{"inline-marker", "file-marker", "token-path-marker", "process-env-marker", os.TempDir()} {
		if strings.Contains(text, m) {
			t.Errorf("an error or warning holds the marker %q", m)
		}
	}
}

// TestLoadWarningsNeverCarryTheValue pins the rule the warnings follow: a
// rejected setting is named by its key, the form it wants and the fallback,
// never by its value, because a credential pasted into the wrong variable
// would otherwise reach the log through Load's warnings or its error.
func TestLoadWarningsNeverCarryTheValue(t *testing.T) {
	const canary = "pasted-credential-canary"
	env := map[string]string{"DB_SPECS": "h:db:u"}
	for _, key := range []string{"DUMP_TIMEOUT", "DUMP_CONCURRENCY", "DUMP_INTERVAL", "DUMP_FREE_KB_WARN", "SHUTDOWN_TIMEOUT"} {
		env[key] = canary
	}
	_, warns, err := Load(envFunc(env))
	if err != nil {
		t.Fatalf("Load() = %v, want nil: every setting above falls back with a warning", err)
	}
	for _, key := range []string{"DUMP_TIMEOUT", "DUMP_CONCURRENCY", "DUMP_INTERVAL", "DUMP_FREE_KB_WARN", "SHUTDOWN_TIMEOUT"} {
		if n := warningsFor(warns, key); n != 1 {
			t.Errorf("Load() gave %d warnings for %s, want 1: %q", n, key, warns)
		}
	}
	for _, w := range warns {
		if strings.Contains(string(w), canary) {
			t.Errorf("warning %q carries the rejected value", w)
		}
	}

	// Values that parse but are refused, clamped or only warned about reach
	// other branches; a distinctive number stands in for the pasted value.
	const num = "987654"
	parsed := []struct{ key, value, also string }{
		{"DUMP_TIMEOUT", "-" + num, ""},
		{"DUMP_TIMEOUT", "9", ""}, // clamped to the 10s minimum
		{"DUMP_CONCURRENCY", "-" + num, ""},
		{"DUMP_INTERVAL", "-" + num + "h", ""},
		{"DUMP_FREE_KB_WARN", "-" + num, ""},
		{"SHUTDOWN_TIMEOUT", "-" + num + "s", ""},
		{"SHUTDOWN_TIMEOUT", "37s", "DUMP_TIMEOUT"}, // below DUMP_TIMEOUT, still used
	}
	for _, tc := range parsed {
		env := map[string]string{"DB_SPECS": "h:db:u", tc.key: tc.value}
		if tc.also != "" {
			env[tc.also] = "300"
		}
		_, warns, err := Load(envFunc(env))
		if err != nil {
			t.Fatalf("Load(%s=%s) = %v, want nil", tc.key, tc.value, err)
		}
		if len(warns) != 1 || !strings.HasPrefix(string(warns[0]), tc.key+" ") {
			t.Errorf("Load(%s=%s) warnings = %q, want one naming %s", tc.key, tc.value, warns, tc.key)
		}
		bare := strings.TrimLeft(strings.TrimRight(tc.value, "hs"), "-")
		for _, w := range warns {
			if strings.Contains(string(w), bare) {
				t.Errorf("Load(%s=%s) warning %q carries the value", tc.key, tc.value, w)
			}
		}
	}

	env = map[string]string{"DB_SPECS": "h:db:u", "DUMP_KEEP": canary}
	if _, _, err := Load(envFunc(env)); err == nil || strings.Contains(err.Error(), canary) {
		t.Errorf("Load() with a malformed DUMP_KEEP = %v, want an error that does not carry the value", err)
	}

	env = map[string]string{"DB_SPECS": "h:db:u", "DUMP_DIR": "/dumps/../" + canary}
	if _, _, err := Load(envFunc(env)); err == nil || strings.Contains(err.Error(), canary) {
		t.Errorf("Load() with a traversing DUMP_DIR = %v, want an error that does not carry the value", err)
	}
}

func warningsFor(warns []Warning, key string) int {
	n := 0
	for _, w := range warns {
		if strings.HasPrefix(string(w), key+" ") {
			n++
		}
	}
	return n
}

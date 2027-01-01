package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/config"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// lookupFrom is an os.LookupEnv over m, so a test environment never reads the
// process's own variables.
func lookupFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

// An unknown subcommand is named by its position with the accepted list, never
// echoed: a Compose command slot can hold a secret expansion.
func TestUnknownSubcommandNamesItsPositionNotItsValue(t *testing.T) {
	const canary = "pgad-canary"
	var code int
	out := stderrOf(t, func() { code = run([]string{"pg-autodump", canary}, lookupFrom(nil)) })
	if code != 2 {
		t.Errorf("unknown subcommand exit = %d, want 2", code)
	}
	for _, want := range []string{"invalid subcommand at argument 1", "serve", "run", "health", "trigger"} {
		if !strings.Contains(out, want) {
			t.Errorf("diagnostic = %q, want it to contain %q", out, want)
		}
	}
	if strings.Contains(out, canary) {
		t.Errorf("diagnostic = %q carries the rejected argument", out)
	}
}

// triggerTimeout's values are traced against internal/dump.dumpOne's per-DB
// ceiling (min(ProbeTimeoutCap, DumpTimeout) probe + DumpTimeout dump), the
// pool's clamp(concurrency,1,len) wave count, and the (1 + cycleQueueCapacity)
// cycles the handler may run; cycleRuntime bills the one cycle the health
// lease tolerates.
func TestTriggerTimeoutAndCycleRuntime(t *testing.T) {
	specs := func(n int) []spec.DBSpec {
		s := make([]spec.DBSpec, n)
		return s
	}
	cases := []struct {
		name        string
		dumpTimeout time.Duration
		concurrency int
		nSpecs      int
		wantTrigger time.Duration
		wantCycle   time.Duration
	}{
		// 0 specs still bills one wave: 1 wave * (300s+min(10s,300s)) + 30s per cycle.
		{"no_specs_floors_at_one_wave", 300 * time.Second, 2, 0, 650 * time.Second, 340 * time.Second},
		// ceil(2/2)=1 wave.
		{"specs_fit_one_wave", 300 * time.Second, 2, 2, 650 * time.Second, 340 * time.Second},
		// ceil(3/2)=2 waves.
		{"specs_span_two_waves", 300 * time.Second, 2, 3, 1270 * time.Second, 650 * time.Second},
		// concurrency<1 coerced to 1: 3 specs => 3 waves.
		{"zero_concurrency_coerced_to_one", 300 * time.Second, 0, 3, 1890 * time.Second, 960 * time.Second},
		// DumpTimeout below the probe cap selects DumpTimeout for the probe.
		{"dump_timeout_below_probe_cap", 5 * time.Second, 2, 1, 50 * time.Second, 40 * time.Second},
		// An absurd but valid DUMP_TIMEOUT saturates instead of wrapping negative,
		// which would expire the trigger's deadline immediately.
		{"absurd_timeout_saturates", 5_000_000_000 * time.Second, 2, 1, maxDuration, 5_000_000_000*time.Second + 40*time.Second},
		// A concurrency near the int limit is one wave, not a wrapped count.
		{"huge_concurrency_is_one_wave", 300 * time.Second, math.MaxInt, 3, 650 * time.Second, 340 * time.Second},
		// Three serial waves of that timeout overflow the wave multiply itself.
		{"absurd_timeout_many_waves_saturates", 5_000_000_000 * time.Second, 1, 3, maxDuration, maxDuration},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{DumpTimeout: tc.dumpTimeout, DumpConcurrency: tc.concurrency, Specs: specs(tc.nSpecs)}
			if got := triggerTimeout(&cfg); got != tc.wantTrigger {
				t.Errorf("triggerTimeout(dumpTimeout=%s, concurrency=%d, specs=%d) = %s, want %s",
					tc.dumpTimeout, tc.concurrency, tc.nSpecs, got, tc.wantTrigger)
			}
			if got := cycleRuntime(&cfg); got != tc.wantCycle {
				t.Errorf("cycleRuntime(dumpTimeout=%s, concurrency=%d, specs=%d) = %s, want %s",
					tc.dumpTimeout, tc.concurrency, tc.nSpecs, got, tc.wantCycle)
			}
		})
	}
}

func TestRunUnknownSubcommand(t *testing.T) {
	got := run([]string{"pg-autodump", "bogus"}, lookupFrom(nil))
	if got != 2 {
		t.Errorf("run with unknown subcommand = %d, want 2", got)
	}
}

// A fatal setting stops all three subcommands with exit code 1 and that
// setting's diagnostic, before any work: a DUMP_DIR with a ".." part rather
// than backups written somewhere else, and a blank DUMP_KEEP, such as an
// empty compose substitution, rather than a prune to the default. No
// PostgreSQL client starts (stubs leave a marker), no cycle lock folder or
// dump file is made, and the server at LISTEN_ADDR sees no request; that
// server holds the address, so a serve past the check fails to bind instead
// of blocking.
func TestRunRefusesAFatalSettingBeforeAnyWork(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "client-ran")
	for _, name := range []string{"pg_dump", "pg_restore", "psql"} {
		stub := "#!/bin/sh\ntouch '" + marker + "'\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cycle := useCycleDir(t)
	for _, tc := range []struct{ setting, dumpDir, keep, diagnostic string }{
		{setting: "DUMP_DIR", dumpDir: "/sub/../dumps", keep: "3", diagnostic: "DUMP_DIR must not contain a"},
		{setting: "DUMP_KEEP", keep: "", diagnostic: "DUMP_KEEP is not a positive integer"},
	} {
		for _, sub := range []string{"serve", "run", "trigger"} {
			base := t.TempDir()
			env := lookupFrom(map[string]string{
				"DB_SPECS": "127.0.0.1:1:db:u", "DUMP_DIR": base + tc.dumpDir, "DUMP_KEEP": tc.keep,
				"DUMP_INTERVAL": "off", "LISTEN_ADDR": srv.Listener.Addr().String(),
				"AUTH_TOKEN": strings.Repeat("ab", 32),
			})
			var code int
			out := stderrOf(t, func() { code = run([]string{"pg-autodump", sub}, env) })
			if code != 1 || !strings.Contains(out, tc.diagnostic) {
				t.Errorf("%s with a fatal %s: exit %d, stderr %q; want 1 and %q", sub, tc.setting, code, out, tc.diagnostic)
			}
			if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
				t.Errorf("%s with a fatal %s: the dump folder holds %d entries (%v), want none", sub, tc.setting, len(entries), err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s with a fatal %s started a PostgreSQL client", sub, tc.setting)
			}
			if _, err := os.Stat(cycle); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s with a fatal %s made the cycle lock folder", sub, tc.setting)
			}
		}
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("LISTEN_ADDR received %d requests, want none", n)
	}
}

// exitForRun exits 0 only for its own fully ok cycle or a busy cycle's
// recorded or already pending request, and names each outcome that ran no
// cycle of its own in one line at its level.
func TestExitForRun(t *testing.T) {
	okRes := []dump.Result{{Reason: dump.ReasonOK}, {Reason: dump.ReasonOK}}
	mixedRes := []dump.Result{{Reason: dump.ReasonOK}, {Reason: dump.ReasonPGError}}
	fault := errors.New("cycle lock unusable")
	type line struct {
		level   slog.Level
		msg     string
		attr    string
		attrVal string
	}
	cases := []struct {
		name    string
		outcome scheduler.Outcome
		err     error
		results []dump.Result
		want    int
		line    *line
	}{
		{"ran all ok", scheduler.OutcomeRan, nil, okRes, 0, nil},
		{"ran one failed", scheduler.OutcomeRan, nil, mixedRes, 1, nil},
		{"ran with no databases", scheduler.OutcomeRan, nil, nil, 1, nil},
		{"ran plus queued rerun all ok", scheduler.OutcomeRanQueued, nil, okRes, 0, nil},
		{"ran plus queued rerun, own cycle failed", scheduler.OutcomeRanQueued, nil, mixedRes, 1, nil},
		{"request recorded", scheduler.OutcomeQueued, nil, nil, 0, &line{slog.LevelInfo, "dump cycle already in flight; rerun request recorded", "outcome", "queued"}},
		{"request already pending", scheduler.OutcomeDiscarded, nil, nil, 0, &line{slog.LevelInfo, "dump cycle already in flight; a rerun is already pending", "outcome", "discarded"}},
		{"gated by shutdown", scheduler.OutcomeGated, nil, nil, 1, &line{slog.LevelWarn, "shutdown signalled before the run started; nothing dumped", "", ""}},
		{"coordination failed", scheduler.OutcomeNone, fault, nil, 1, &line{slog.LevelError, "cycle coordination failed; nothing ran", "err", "cycle lock unusable"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log, rec := capture.New()
			if got := exitForRun(tc.outcome, tc.err, tc.results, log); got != tc.want {
				t.Errorf("exitForRun(%v, %v) = %d, want %d", tc.outcome, tc.err, got, tc.want)
			}
			if tc.line == nil {
				if rec.Len() != 0 {
					t.Errorf("log = %q, want none", rec.Messages())
				}
				return
			}
			if got := rec.CountLevel(tc.line.level, tc.line.msg); got != 1 || rec.Len() != 1 {
				t.Errorf("log = %q, want one %v %q line", rec.Messages(), tc.line.level, tc.line.msg)
			}
			if tc.line.attr != "" {
				if got, ok := rec.AttrValueExact(capture.Message(tc.line.msg), capture.AttrName(tc.line.attr)); !ok || got != tc.line.attrVal {
					t.Errorf("%s = %q (logged %t), want %q", tc.line.attr, got, ok, tc.line.attrVal)
				}
			}
		})
	}
}

// useCycleDir points cycleDir at a folder of the test's own for its life, so
// a test of runServer or runOnce never shares the real /tmp/pg-autodump.
// Those tests swap process-wide state (slog's default, os.Stderr, PATH), so
// none runs in parallel.
func useCycleDir(t *testing.T) string {
	t.Helper()
	old := cycleDir
	cycleDir = filepath.Join(t.TempDir(), "pg-autodump")
	t.Cleanup(func() { cycleDir = old })
	return cycleDir
}

// A `run` started while another process holds the cycle lock records one
// request for it and exits 0 at once, dumping nothing itself.
func TestRunOnceBehindAHeldCycleLockRecordsARequest(t *testing.T) {
	dir := useCycleDir(t)
	fakeClientPATH(t)
	if err := ensureCycleDir(dir, discardLogger()); err != nil {
		t.Fatal(err)
	}
	lock, ok, err := scheduler.TryLock(filepath.Join(dir, scheduler.ExclusiveLockName))
	if err != nil || !ok {
		t.Fatalf("TryLock(cycle.lock) = ok=%v err=%v, want held", ok, err)
	}
	defer lock.Unlock()
	oldStderr, oldLog := os.Stderr, slog.Default()
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = devNull
	t.Cleanup(func() { os.Stderr = oldStderr; slog.SetDefault(oldLog); _ = devNull.Close() })

	env := lookupFrom(map[string]string{"DB_SPECS": "h:5432:db:u", "DUMP_DIR": t.TempDir()})
	if got := run([]string{"pg-autodump", "run"}, env); got != 0 {
		t.Fatalf("run behind a held cycle lock = %d, want 0", got)
	}
	if n, err := scheduler.NewExclusive(dir).Pending(); err != nil || n != 1 {
		t.Errorf("pending requests = %d (err %v), want 1", n, err)
	}
}

// newCycleExclusive's gate is its context: once ctx ends, a start in either
// mode is refused as OutcomeGated and its job never runs.
func TestNewCycleExclusiveGatesOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	ex, err := newCycleExclusive(ctx, filepath.Join(t.TempDir(), "pg-autodump"), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if outcome, err := ex.RunOrSkip(func() error { return nil }); outcome != scheduler.OutcomeRan || err != nil {
		t.Fatalf("RunOrSkip before shutdown = (%v, %v), want (ran, nil)", outcome, err)
	}
	cancel()
	for name, run := range map[string]func(func() error) (scheduler.Outcome, error){"skip mode": ex.RunOrSkip, "queue mode": ex.Run} {
		outcome, err := run(func() error {
			t.Errorf("%s ran its job after shutdown", name)
			return nil
		})
		if outcome != scheduler.OutcomeGated || err != nil {
			t.Errorf("%s after shutdown = (%v, %v), want (gated, nil)", name, outcome, err)
		}
	}
}

// requireSetgidWidensMkdir makes the parent setgid and proves the kernel
// widens a mkdir's mode underneath it, skipping the caller otherwise: without
// this witness, a test cannot distinguish a verified create from an
// unverified one on a filesystem that honours every mode request.
func requireSetgidWidensMkdir(t *testing.T, parent string) {
	t.Helper()
	if err := os.Chmod(parent, 0o700|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	witness := filepath.Join(parent, "witness")
	if err := os.Mkdir(witness, 0o700); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(witness)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSetgid == 0 {
		t.Skipf("kernel did not widen a 0o700 mkdir under a setgid parent (got %v); "+
			"this test cannot distinguish a verified create from an unverified one here", fi.Mode())
	}
}

// The cycle directory holds the flock serializing the resident server against
// an exec'd `pg-autodump run`, so the folder it creates is owner-only as
// stored, not merely requested: os.MkdirAll never checks what was stored.
func TestEnsureCycleDirSetsTheModeItCreated(t *testing.T) {
	parent := t.TempDir()
	requireSetgidWidensMkdir(t, parent)

	dir := filepath.Join(parent, "pg-autodump")
	if err := ensureCycleDir(dir, discardLogger()); err != nil {
		t.Fatalf("ensureCycleDir: %v", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode(); got != os.ModeDir|0o700 {
		t.Fatalf("created dir mode = %v, want %v: the mode the mkdir stored was kept",
			got, os.ModeDir|0o700)
	}
}

// A cycle folder its group can reach, such as one on a /tmp the operator
// mounted with an inheritable grant, is used and warned about, never refused.
func TestEnsureCycleDirWarnsAboutAFolderOthersCanReach(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pg-autodump")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o750); err != nil { // Mkdir applies umask; force the wide mode explicitly
		t.Fatal(err)
	}
	log, rec := capture.New()

	if err := ensureCycleDir(dir, log); err != nil {
		t.Fatalf("ensureCycleDir(a 0750 folder it owns) = %v, want nil", err)
	}
	got, ok := rec.AttrValueExact("cycle.lock_folder.reach_wide", "reach")
	if !ok || (got != "directory reachable by group bits" && got != "directory reachable by owning group") {
		t.Errorf("reach warning = %q (logged %t), want the folder's group; log: %q", got, ok, rec.Messages())
	}
}

// A symlink planted at the cycle-directory path is refused, not followed:
// os.MkdirAll would resolve it and relocate the cycle lock onto a file the
// planter controls.
func TestEnsureCycleDirRefusesSymlink(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "pg-autodump")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureCycleDir(link, discardLogger()); err == nil {
		t.Fatal("symlinked cycle dir accepted; want refusal")
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testHosts is the fixtures' ALLOWED_HOSTS: httptest's default Host, so a
// request a test builds is admitted as a listed name.
const testHosts = "example.com"

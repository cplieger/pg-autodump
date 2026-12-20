package main

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx/capture"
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

// A fatal DUMP_DIR (a ".." component) aborts startup with exit code 1 for
// all three subcommands, rather than silently relocating backups to the
// default directory.
func TestRunAbortsOnFatalDumpDir(t *testing.T) {
	env := lookupFrom(map[string]string{"DUMP_DIR": "/dumps/../etc"})
	for _, sub := range []string{"serve", "run", "trigger"} {
		if got := run([]string{"pg-autodump", sub}, env); got != 1 {
			t.Errorf("run %q with traversal DUMP_DIR = %d, want 1", sub, got)
		}
	}
}

// exitForRun maps the one-shot cycle outcome to the process exit code: 0 iff
// the invocation's own run was fully ok OR its demand was queued/discarded
// for the active runner; a gated start or an infrastructure failure exits 1;
// a coordination error after a successful run does not fail the run.
func TestExitForRun(t *testing.T) {
	okRes := []dump.Result{{Reason: dump.ReasonOK}, {Reason: dump.ReasonOK}}
	mixedRes := []dump.Result{{Reason: dump.ReasonOK}, {Reason: dump.ReasonPGError}}
	infraErr := errors.New("queue file unusable")

	cases := []struct {
		name    string
		outcome scheduler.Outcome
		exErr   error
		results []dump.Result
		ran     bool
		want    int
	}{
		{"ran all ok", scheduler.OutcomeRan, nil, okRes, true, 0},
		{"ran one failed", scheduler.OutcomeRan, nil, mixedRes, true, 1},
		{"ran with no databases", scheduler.OutcomeRan, nil, nil, true, 1},
		{"ran plus queued rerun all ok", scheduler.OutcomeRanQueued, nil, okRes, true, 0},
		{"ran ok with late coordination error", scheduler.OutcomeRan, infraErr, okRes, true, 0},
		{"queued behind in-flight cycle", scheduler.OutcomeQueued, nil, nil, false, 0},
		{"discarded (queue full) still success", scheduler.OutcomeDiscarded, nil, nil, false, 0},
		{"gated by shutdown", scheduler.OutcomeGated, nil, nil, false, 1},
		{"infrastructure failure ran nothing", scheduler.OutcomeNone, infraErr, nil, false, 1},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitForRun(tc.outcome, tc.exErr, tc.results, tc.ran, log); got != tc.want {
				t.Errorf("exitForRun(%v, %v, ran=%v) = %d, want %d",
					tc.outcome, tc.exErr, tc.ran, got, tc.want)
			}
		})
	}
}

// A gated start's counter file error reaches the log: scheduler returns it
// beside OutcomeGated, and nothing else reports it.
func TestExitForRunLogsTheGatedCounterError(t *testing.T) {
	log, rec := capture.New()
	if got := exitForRun(scheduler.OutcomeGated, errors.New("queue file unusable"), nil, false, log); got != 1 {
		t.Fatalf("exitForRun(gated, counter error) = %d, want 1", got)
	}
	const msg = "shutdown signalled before the run started; nothing dumped"
	if got := rec.CountLevel(slog.LevelWarn, msg); got != 1 {
		t.Errorf("WARN %q lines = %d, want 1; log: %q", msg, got, rec.Messages())
	}
	if got, ok := rec.AttrValue(msg, "err"); !ok || got != "queue file unusable" {
		t.Errorf("err = %q (logged %t), want the counter error; log: %q", got, ok, rec.Messages())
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

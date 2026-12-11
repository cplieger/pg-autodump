package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/slogx"
	"github.com/cplieger/pg-autodump/internal/config"
	"github.com/cplieger/pg-autodump/internal/dump"
)

const (
	alertsDir   = "../../alerts"
	promqlRules = alertsDir + "/promql.yaml"
	logqlRules  = alertsDir + "/logql.yaml"
)

// downPG dumps every database except those on host "down", whose probe is
// refused.
type downPG struct{}

func (downPG) Probe(_ context.Context, c dump.Conn) (int, dump.FailKind, error) {
	if c.Host == "down" {
		return 0, dump.FailConnect, nil
	}
	return 18, dump.FailNone, nil
}

func (downPG) Dump(_ context.Context, _ dump.Conn, w io.Writer) (int, string, error) {
	_, _ = io.WriteString(w, "PGDMP-fake")
	return 0, "", nil
}

func (downPG) VerifyTOC(context.Context, string) error { return nil }

// Two DB_SPECS for cycleEnv: one database that dumps, and the same plus one
// whose server refuses the connection.
const (
	goodSpecs   = "h1:5432:app:u"
	failedSpecs = "h1:5432:app:u down:5432:app:u"
)

// cycleEnv is the config of specs on a fresh DUMP_DIR.
func cycleEnv(t *testing.T, specs string) config.Config {
	t.Helper()
	env := map[string]string{"DB_SPECS": specs, "DUMP_DIR": t.TempDir()}
	cfg, _, err := config.Load(lookupFrom(env))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// runCycle runs one cycle over cfg through the real orchestrator, logging
// through the production text handler, and returns the log.
func runCycle(ctx context.Context, t *testing.T, cfg *config.Config, metrics dump.Recorder) string {
	t.Helper()
	var buf bytes.Buffer
	handler, _ := slogx.NewHandler(slogx.Options{Output: &buf})
	orch := dump.New(&dump.Params{
		PG:          downPG{},
		Logger:      slog.New(handler),
		Metrics:     metrics,
		DumpDir:     cfg.DumpDir,
		Specs:       cfg.Specs,
		DumpTimeout: cfg.DumpTimeout,
		Concurrency: cfg.DumpConcurrency,
		Keep:        cfg.DumpKeep,
	})
	orch.Run(ctx)
	return buf.String()
}

// oneSided names the alerts that exist in one rule file only, with the alert
// that covers the same problem in the other file.
var oneSided = map[string]string{
	"PgAutodumpDumpStale":    "PgAutodumpCycleMissing",
	"PgAutodumpDown":         "PgAutodumpCycleMissing",
	"PgAutodumpCycleMissing": "PgAutodumpDumpStale",
}

// promqlReleased and logqlReleased are every alert name each file has shipped,
// so dropping or renaming one is a decision in the diff.
var (
	promqlReleased = map[string]string{"PgAutodumpDown": "", "PgAutodumpDumpFailed": "", "PgAutodumpDumpStale": ""}
	logqlReleased  = map[string]string{"PgAutodumpDumpFailed": "", "PgAutodumpCycleMissing": ""}
)

func ruleExpr(t *testing.T, path, alert string) string {
	t.Helper()
	rules := alertrules.Load(t, path)
	i := slices.IndexFunc(rules, func(r alertrules.Rule) bool { return r.Alert == alert })
	if i < 0 {
		t.Fatalf("%s holds no alert %s", path, alert)
	}
	return rules[i].Expr
}

// TestPromQLRulesFitTheServedRegistry holds alerts/promql.yaml to the registry
// runServer serves, so a renamed or dropped series fails the build instead of
// silencing an alert. CheckPromQL checks only the series a rule names, so a
// rule that names none (time() > 0) is failed here.
func TestPromQLRulesFitTheServedRegistry(t *testing.T) {
	cfg := cycleEnv(t, failedSpecs)
	reg, _ := newRegistry(&cfg, startupRecord{}, time.Now(), discardLogger())
	alertrules.CheckPromQL(t, alertsDir, alertrules.PromQL{
		Build:    func(testing.TB, alertrules.ConditionRead) *measure.Registry { return reg },
		Released: promqlReleased,
	})
	fams, err := reg.Gather(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	served := []string{"up"}
	for _, f := range fams {
		served = append(served, f.Name)
	}
	for _, r := range alertrules.Load(t, promqlRules) {
		reads := slices.ContainsFunc(served, func(name string) bool {
			return regexp.MustCompile(`(^|[^a-zA-Z0-9_:])` + regexp.QuoteMeta(name) + `(_bucket|_sum|_count)?($|[^a-zA-Z0-9_:])`).MatchString(r.Expr)
		})
		if !reads {
			t.Errorf("%s reads no series the page serves: %s", r.Alert, r.Expr)
		}
	}
}

// TestLogQLRulesFitTheLinesACycleWrites holds alerts/logql.yaml to the lines a
// good and a failed cycle write, and to alerts/promql.yaml's alert names. Every
// rule reads the `dump cycle complete` record each cycle writes once.
func TestLogQLRulesFitTheLinesACycleWrites(t *testing.T) {
	var lines, records []string
	for _, specs := range []string{goodSpecs, failedSpecs} {
		cfg := cycleEnv(t, specs)
		for line := range strings.Lines(runCycle(t.Context(), t, &cfg, nil)) {
			line = strings.TrimSuffix(line, "\n")
			lines = append(lines, line)
			if strings.Contains(line, "dump cycle complete") {
				records = append(records, line)
			}
		}
	}
	alertrules.CheckLogQL(t, alertsDir, alertrules.LogQL{
		Lines:       lines,
		Released:    logqlReleased,
		Unpaired:    oneSided,
		Alternative: true,
	})
	if len(records) != 2 {
		t.Fatalf("two cycles wrote %d dump cycle complete lines, want 2", len(records))
	}
	for _, r := range alertrules.Load(t, logqlRules) {
		for _, rec := range records {
			if !alertrules.Matches(t, logqlRules, r.Alert, rec) {
				t.Errorf("%s does not select the record %q", r.Alert, rec)
			}
		}
	}
}

// TestHeadersNameTheOneSidedAlerts keeps each one-sided alert and its cover in
// both file headers, where a user deciding which file to load reads them.
func TestHeadersNameTheOneSidedAlerts(t *testing.T) {
	for _, path := range []string{promqlRules, logqlRules} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		header, _, _ := strings.Cut(string(raw), "groups:")
		for alert, cover := range oneSided {
			if !strings.Contains(header, alert) || !strings.Contains(header, cover) {
				t.Errorf("%s header does not name %s and its cover %s", path, alert, cover)
			}
		}
	}
}

// windowRe reads a LogQL range in hours; ageRe a PromQL age written as
// `> N * 3600`.
var (
	windowRe = regexp.MustCompile(`\[(\d+)h\]`)
	ageRe    = regexp.MustCompile(`>\s*(\d+)\s*\*\s*3600`)
)

// TestWindowsAreTwoDefaultIntervalsPlusARun keeps every window at two runs of
// the default DUMP_INTERVAL plus two hours for the run: above the health
// lease at the defaults, so a timer that stops turns the container unhealthy
// before the stale and missing-cycle alerts fire.
func TestWindowsAreTwoDefaultIntervalsPlusARun(t *testing.T) {
	want := 2*config.DefaultDumpInterval + 2*time.Hour
	env := map[string]string{"DB_SPECS": "h1:5432:app:u"}
	cfg, _, err := config.Load(lookupFrom(env))
	if err != nil {
		t.Fatal(err)
	}
	if lease := healthzLease(&cfg).Duration(); want <= lease {
		t.Fatalf("window %s is not above the default health lease %s", want, lease)
	}
	for _, r := range alertrules.Load(t, logqlRules) {
		m := windowRe.FindStringSubmatch(r.Expr)
		if m == nil {
			t.Errorf("%s has no range in hours: %s", r.Alert, r.Expr)
			continue
		}
		hours, _ := strconv.Atoi(m[1])
		if got := time.Duration(hours) * time.Hour; got != want {
			t.Errorf("%s ranges over %s, want %s", r.Alert, got, want)
		}
	}
	m := ageRe.FindStringSubmatch(ruleExpr(t, promqlRules, "PgAutodumpDumpStale"))
	if m == nil {
		t.Fatal("PgAutodumpDumpStale compares no age in hours")
	}
	hours, _ := strconv.Atoi(m[1])
	if got := time.Duration(hours) * time.Hour; got != want {
		t.Errorf("PgAutodumpDumpStale waits %s, want %s", got, want)
	}
}

var (
	lineFilterRe = regexp.MustCompile("\\|= `([^`]+)`")
	logfmtRe     = regexp.MustCompile(`\| logfmt (\w+) \| unwrap (\w+)`)
	logfmtPairRe = regexp.MustCompile(`(\w+)=("(?:[^"\\]|\\.)*"|\S*)`)
)

// logfmtFields parses one slog text line.
func logfmtFields(line string) map[string]string {
	fields := make(map[string]string)
	for _, m := range logfmtPairRe.FindAllStringSubmatch(line, -1) {
		v := m[2]
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		}
		fields[m[1]] = v
	}
	return fields
}

// cycleRecords runs one real cycle over specs and returns the value of field
// on each line filter selects: the records a LogQL rule sees for that cycle.
func cycleRecords(ctx context.Context, t *testing.T, specs, filter, field string) []float64 {
	t.Helper()
	cfg := cycleEnv(t, specs)
	var values []float64
	for line := range strings.Lines(runCycle(ctx, t, &cfg, nil)) {
		if !strings.Contains(line, filter) {
			continue
		}
		v, err := strconv.ParseFloat(logfmtFields(line)[field], 64)
		if err != nil {
			t.Fatalf("record %q carries no number in %s", line, field)
		}
		values = append(values, v)
	}
	return values
}

// TestLogQLDumpFailedHoldsUntilACycleSucceeds is the state rule's fixture over
// the records real cycles write: the latest record in the window decides, so
// a failed cycle fires it until a good cycle follows, and a cycle a shutdown
// cut short changes nothing either way.
func TestLogQLDumpFailedHoldsUntilACycleSucceeds(t *testing.T) {
	expr := ruleExpr(t, logqlRules, "PgAutodumpDumpFailed")
	if !strings.HasPrefix(expr, "last_over_time(") || !strings.Contains(expr, ") by (container) > 0") {
		t.Fatalf("PgAutodumpDumpFailed is not last_over_time by container > 0: %s", expr)
	}
	m := windowRe.FindStringSubmatch(expr)
	filter := lineFilterRe.FindStringSubmatch(expr)
	field := logfmtRe.FindStringSubmatch(expr)
	if m == nil || filter == nil || field == nil {
		t.Fatalf("PgAutodumpDumpFailed has no range, line filter or unwrapped field: %s", expr)
	}
	hours, _ := strconv.Atoi(m[1])
	window := time.Duration(hours) * time.Hour

	cutShort, cancel := context.WithCancel(t.Context())
	cancel()
	cycles := map[string][]float64{
		"good":      cycleRecords(t.Context(), t, goodSpecs, filter[1], field[2]),
		"failed":    cycleRecords(t.Context(), t, failedSpecs, filter[1], field[2]),
		"cut short": cycleRecords(cutShort, t, goodSpecs, filter[1], field[2]),
	}
	type record struct {
		at     time.Duration
		failed float64
	}
	// firing evaluates last_over_time(...)[window] > 0 at `at` over the
	// records of cycles run one a day, the first at 0.
	firing := func(at time.Duration, kinds ...string) bool {
		var recs []record
		for day, kind := range kinds {
			for _, v := range cycles[kind] {
				recs = append(recs, record{at: time.Duration(day) * 24 * time.Hour, failed: v})
			}
		}
		last, seen := 0.0, false
		for _, r := range recs {
			if r.at <= at && at-r.at < window {
				last, seen = r.failed, true
			}
		}
		return seen && last > 0
	}

	if !firing(time.Hour, "failed") {
		t.Error("does not fire an hour after a failed cycle")
	}
	if !firing(23*time.Hour, "failed") {
		t.Error("resolved 23 hours after a failed cycle with no cycle since; a count window would, a state rule must not")
	}
	if firing(25*time.Hour, "failed", "good") {
		t.Error("still fires after a good cycle followed the failed one")
	}
	if firing(25*time.Hour, "good", "cut short") {
		t.Error("fires after a good cycle and then a cycle a shutdown cut short; want it to stay resolved")
	}
	if !firing(25*time.Hour, "failed", "cut short") {
		t.Error("resolved after a failed cycle and then a cycle a shutdown cut short; want it still firing")
	}
}

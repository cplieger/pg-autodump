package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/dump"
	"github.com/cplieger/pg-autodump/internal/httpapi"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// tickerPG is an always-successful dump.PGTool counting dump calls, so a test
// can assert whether the startup dump ran without parsing logs.
type tickerPG struct{ dumps atomic.Int32 }

func (*tickerPG) Probe(context.Context, dump.Conn) (int, dump.FailKind, error) {
	return 18, dump.FailNone, nil
}

func (p *tickerPG) Dump(_ context.Context, _ dump.Conn, w io.Writer) (int, string, error) {
	p.dumps.Add(1)
	_, _ = io.WriteString(w, "PGDMP-fake")
	return 0, "", nil
}

func (*tickerPG) VerifyTOC(context.Context, string) error { return nil }

// syncBuffer lets the test poll log output while the timer goroutine writes
// it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// tickerFixture wires a real Trigger (guard + cycle lock + orchestrator) over
// a fake PGTool dumping into dir, logging into buf.
func tickerFixture(t *testing.T, dir string, buf *syncBuffer) (*httpapi.Trigger, *tickerPG, *slog.Logger) {
	t.Helper()
	pgf := &tickerPG{}
	log := slog.New(slog.NewTextHandler(buf, nil))
	orch := dump.New(&dump.Params{
		PG:          pgf,
		Logger:      log,
		DumpDir:     dir,
		Specs:       []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
		DumpTimeout: 30 * time.Second,
		Concurrency: 1,
		Keep:        1,
	})
	cycle := scheduler.NewExclusive(t.TempDir(), scheduler.WithLogger(log))
	return httpapi.NewTrigger(&dump.Guard{}, cycle, orch), pgf, log
}

// startTestTicker reads the record in dir as the server does at boot, then
// starts the timer with a 24h interval and returns a stop func that cancels
// and joins it.
func startTestTicker(t *testing.T, dir string, trig *httpapi.Trigger, log *slog.Logger) (stop func()) {
	t.Helper()
	const interval = 24 * time.Hour
	rec := readStartupRecord(dump.StampPath(dir), interval, time.Now(), log)
	ctx, cancel := context.WithCancel(t.Context())
	done := startTicker(ctx, rec, interval, trig, log)
	return func() {
		cancel()
		<-done
	}
}

// waitFor polls cond with a deadline so a broken startup decision fails with
// a diagnostic instead of hanging.
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// freshRecord is the boot reading of a fully successful cycle that ended
// interval-left ago, so the first scheduled dump is left away.
func freshRecord(interval, left time.Duration) startupRecord {
	at := time.Now().Add(left - interval)
	return startupRecord{lastRun: at, last: scheduler.RunRecord{Time: at, OK: true}, fresh: true, known: true}
}

// seedRecord writes a last-run record in the stamp's documented on-disk form.
func seedRecord(t *testing.T, dir string, at time.Time, outcome string) {
	t.Helper()
	line := at.UTC().Format(time.RFC3339Nano) + " " + outcome + "\n"
	if err := os.WriteFile(dump.StampPath(dir), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

// startupLine is the ticker's line before a startup dump.
const startupLine = "startup dump starting; no fully successful cycle within one interval at boot"

// With no record (first boot, or an unpersisted volume) the startup dump
// fires, and the completed cycle writes a successful record.
func TestRunTickerFiresStartupDumpWithNoRecord(t *testing.T) {
	dir := t.TempDir()
	var buf syncBuffer
	trig, pgf, log := tickerFixture(t, dir, &buf)
	stamp := scheduler.NewStamp(dump.StampPath(dir))

	stop := startTestTicker(t, dir, trig, log)
	waitFor(t, func() bool {
		rec, known := stamp.Last()
		return known && rec.OK
	}, "the startup cycle to record a successful run")
	stop()

	if got := pgf.dumps.Load(); got != 1 {
		t.Errorf("dump calls = %d, want 1 (startup dump exactly once)", got)
	}
	if !strings.Contains(buf.String(), startupLine) {
		t.Errorf("log = %q, want a %q line", buf.String(), startupLine)
	}
}

// A record older than one interval no longer answers the freshness question:
// the startup dump fires and refreshes it.
func TestRunTickerFiresStartupDumpWithStaleRecord(t *testing.T) {
	dir := t.TempDir()
	seeded := time.Now().Add(-48 * time.Hour)
	seedRecord(t, dir, seeded, "ok")
	var buf syncBuffer
	trig, pgf, log := tickerFixture(t, dir, &buf)
	stamp := scheduler.NewStamp(dump.StampPath(dir))

	stop := startTestTicker(t, dir, trig, log)
	waitFor(t, func() bool {
		rec, known := stamp.Last()
		return known && rec.Time.After(seeded.Add(time.Hour))
	}, "the startup cycle to replace the stale record")
	stop()

	if got := pgf.dumps.Load(); got != 1 {
		t.Errorf("dump calls = %d, want 1 (a 48h-old record with a 24h interval is due)", got)
	}
}

// A fresh fully-successful record inherited from the previous container
// suppresses the startup dump, and the skip is logged with the inherited
// record time.
func TestRunTickerSkipsStartupDumpAfterFreshSuccess(t *testing.T) {
	dir := t.TempDir()
	stamp := scheduler.NewStamp(dump.StampPath(dir))
	if err := stamp.Record(true); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(dump.StampPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	trig, pgf, log := tickerFixture(t, dir, &buf)

	stop := startTestTicker(t, dir, trig, log)
	waitFor(t, func() bool {
		return strings.Contains(buf.String(), "startup dump skipped; the last cycle fully succeeded within one interval")
	}, "the startup-skip log line")
	stop()

	if got := pgf.dumps.Load(); got != 0 {
		t.Errorf("dump calls = %d, want 0 (a fresh successful record suppresses the startup dump)", got)
	}
	if !strings.Contains(buf.String(), "last_success=") {
		t.Errorf("skip line lacks the inherited record time; log = %q", buf.String())
	}
	after, err := os.ReadFile(dump.StampPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("record changed from %q to %q; a skipped startup must not rewrite it", before, after)
	}
}

// A fresh but FAILED record does not suppress the startup dump: a partially
// failed cycle leaves fresh dump files behind, but the boot retries the whole
// cycle until one fully succeeds.
func TestRunTickerFiresStartupDumpAfterFailedCycleRecord(t *testing.T) {
	dir := t.TempDir()
	stamp := scheduler.NewStamp(dump.StampPath(dir))
	if err := stamp.Record(false); err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	trig, pgf, log := tickerFixture(t, dir, &buf)

	stop := startTestTicker(t, dir, trig, log)
	waitFor(t, func() bool {
		rec, known := stamp.Last()
		return known && rec.OK
	}, "the startup cycle to replace the failed record with a successful one")
	stop()

	if got := pgf.dumps.Load(); got != 1 {
		t.Errorf("dump calls = %d, want 1 (a fresh failed record must not suppress the retry)", got)
	}
	if !strings.Contains(buf.String(), startupLine) {
		t.Errorf("log = %q, want a %q line", buf.String(), startupLine)
	}
}

// With no record the first dump runs at boot, and the next waits one whole
// interval: the startup dump is the loop's first run, not an extra one.
func TestRunTicker_NoRecordDumpsAtOnceThenWaitsAnInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		var buf syncBuffer
		trig, pgf, log := tickerFixture(t, dir, &buf)

		stop := startTestTicker(t, dir, trig, log)
		defer stop()
		synctest.Wait()
		if got := pgf.dumps.Load(); got != 1 {
			t.Fatalf("dump calls at boot = %d, want 1; log = %q", got, buf.String())
		}
		time.Sleep(24*time.Hour - time.Second)
		synctest.Wait()
		if got := pgf.dumps.Load(); got != 1 {
			t.Errorf("dump calls a second short of one interval after the startup dump = %d, want 1", got)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := pgf.dumps.Load(); got != 2 {
			t.Errorf("dump calls a second past one interval after the startup dump = %d, want 2; log = %q", got, buf.String())
		}
	})
}

func TestRunTicker_RecentSuccessWaitsTheRestOfTheInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		seedRecord(t, dir, time.Now().Add(-23*time.Hour), "ok")
		var buf syncBuffer
		trig, pgf, log := tickerFixture(t, dir, &buf)

		stop := startTestTicker(t, dir, trig, log)
		defer stop()
		time.Sleep(time.Hour - time.Second)
		synctest.Wait()
		if got := pgf.dumps.Load(); got != 0 {
			t.Fatalf("dump calls a second before the interval ran out = %d, want 0; log = %q", got, buf.String())
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := pgf.dumps.Load(); got != 1 {
			t.Errorf("dump calls once the interval ran out = %d, want 1; log = %q", got, buf.String())
		}
	})
}

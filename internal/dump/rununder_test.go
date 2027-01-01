package dump

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/spec"
)

const queueFaultMsg = "cycle queue file failed"

// runUnderOrchestrator is an orchestrator over one database, logging to the
// returned recorder, whose first dump succeeds and every later one fails, so
// a test can tell the first cycle's results from a rerun's. calls counts the
// dumps.
func runUnderOrchestrator(t *testing.T) (orch *Orchestrator, rec *capture.Recorder, calls *atomic.Int32) {
	t.Helper()
	log, rec := capture.New()
	calls = &atomic.Int32{}
	pgf := &fakePG{dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
		_, _ = io.WriteString(w, "PGDMP-fake")
		if calls.Add(1) > 1 {
			return 1, "rerun failed", nil
		}
		return 0, "", nil
	}}
	orch = New(&Params{
		PG: pgf, Logger: log, DumpDir: t.TempDir(), DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: 1,
		Specs: []spec.DBSpec{{Host: "h", Port: 5432, DBName: "app", User: "u"}},
	})
	return orch, rec, calls
}

// requireQueueFault requires the counter fault, an error containing cause, in
// exactly one record, a WARN queueFaultMsg naming want, or in none when want
// is nil. cause must not be empty.
func requireQueueFault(t *testing.T, rec *capture.Recorder, want *scheduler.Outcome, cause string) {
	t.Helper()
	if cause == "" {
		t.Fatal("requireQueueFault needs a cause to search for")
	}
	var carrying []slog.Record
	for _, r := range rec.Records() {
		if r.Message == queueFaultMsg || strings.Contains(r.Message, cause) || recordHolds(&r, cause) {
			carrying = append(carrying, r)
		}
	}
	if want == nil {
		if len(carrying) != 0 {
			t.Errorf("records = %q, want none to carry the fault", rec.Messages())
		}
		return
	}
	if len(carrying) != 1 || carrying[0].Level != slog.LevelWarn || carrying[0].Message != queueFaultMsg {
		t.Fatalf("records carrying the fault = %d, want one WARN %q; log: %q", len(carrying), queueFaultMsg, rec.Messages())
	}
	if got, ok := rec.AttrValueExact(queueFaultMsg, "outcome"); !ok || got != want.String() {
		t.Errorf("outcome = %q (logged %t), want %q", got, ok, want)
	}
	if !rec.AttrContains(queueFaultMsg, "err", cause) {
		t.Errorf("err does not contain %q; log: %q", cause, rec.Messages())
	}
}

// recordHolds reports whether an attribute value of r contains sub.
func recordHolds(r *slog.Record, sub string) bool {
	found := false
	r.Attrs(func(a slog.Attr) bool {
		found = strings.Contains(a.Value.String(), sub)
		return !found
	})
	return found
}

// RunUnder answers the first cycle's results and an error only beside
// OutcomeNone. A counter fault beside any other outcome is one WARN with the
// outcome and the error, and the call answers as the outcome alone says.
func TestRunUnderReportsACounterFaultBesideItsOutcome(t *testing.T) {
	fault := errors.New("counter file fault")
	for _, tc := range []struct {
		outcome scheduler.Outcome
		cycles  int
		err     error
	}{
		{scheduler.OutcomeRan, 1, nil},
		{scheduler.OutcomeRan, 1, fault},
		{scheduler.OutcomeRanQueued, 2, nil},
		{scheduler.OutcomeRanQueued, 2, fault},
		{scheduler.OutcomeQueued, 0, nil},
		{scheduler.OutcomeDiscarded, 0, nil},
		{scheduler.OutcomeSkipped, 0, nil},
		{scheduler.OutcomeSkipped, 0, fault},
		{scheduler.OutcomeGated, 0, nil},
		{scheduler.OutcomeGated, 0, fault},
		{scheduler.OutcomeNone, 0, fault},
	} {
		t.Run(fmt.Sprintf("%s with error %t", tc.outcome, tc.err != nil), func(t *testing.T) {
			orch, rec, calls := runUnderOrchestrator(t)
			results, outcome, err := orch.RunUnder(t.Context(), func(job func() error) (scheduler.Outcome, error) {
				for range tc.cycles {
					if err := job(); err != nil {
						t.Errorf("job() = %v, want nil: a cycle's results are not a job error", err)
					}
				}
				return tc.outcome, tc.err
			})
			if outcome != tc.outcome {
				t.Errorf("outcome = %v, want %v", outcome, tc.outcome)
			}
			wantErr := tc.outcome == scheduler.OutcomeNone
			if (err != nil) != wantErr || wantErr && !errors.Is(err, fault) {
				t.Errorf("err = %v, want the fault only beside none", err)
			}
			if got := calls.Load(); got != int32(tc.cycles) {
				t.Errorf("dumps = %d, want %d", got, tc.cycles)
			}
			switch {
			case tc.cycles == 0 && results != nil:
				t.Errorf("results = %+v, want nil: no cycle ran", results)
			case tc.cycles > 0 && (len(results) != 1 || results[0].Reason != ReasonOK):
				t.Errorf("results = %+v, want the first cycle's one ok result", results)
			}
			var want *scheduler.Outcome
			if tc.err != nil && !wantErr {
				want = &tc.outcome
			}
			requireQueueFault(t, rec, want, fault.Error())
		})
	}
}

// breakCounterFile puts a folder where the cycle's counter file goes: unlike a
// mode, it fails every counter read for root too.
func breakCounterFile(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, scheduler.ExclusiveQueueName), 0o700); err != nil {
		t.Fatal(err)
	}
}

// Over a real Exclusive whose counter file is unusable, a closed shutdown gate
// and a held cycle lock dump nothing and answer as their outcome alone says,
// with the fault logged once; a queue-mode call that finds the lock held
// cannot record its request, so it answers OutcomeNone with the fault.
func TestRunUnderAnUnusableCounterFile(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name     string
		gate     <-chan struct{}
		holdLock bool
		queue    bool
		want     scheduler.Outcome
	}{
		{"skip mode, gate closed", cancelled.Done(), false, false, scheduler.OutcomeGated},
		{"queue mode, gate closed", cancelled.Done(), false, true, scheduler.OutcomeGated},
		{"skip mode, lock held", nil, true, false, scheduler.OutcomeSkipped},
		{"queue mode, lock held", nil, true, true, scheduler.OutcomeNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			breakCounterFile(t, dir)
			if tc.holdLock {
				lock, ok, err := scheduler.TryLock(filepath.Join(dir, scheduler.ExclusiveLockName))
				if err != nil || !ok {
					t.Fatalf("TryLock(cycle.lock) = ok=%v err=%v, want held", ok, err)
				}
				defer lock.Unlock()
			}
			ex := scheduler.NewExclusive(dir, scheduler.WithLogger(slog.New(slog.DiscardHandler)), scheduler.WithGate(tc.gate))
			coordinate := ex.RunOrSkip
			if tc.queue {
				coordinate = ex.Run
			}
			orch, rec, calls := runUnderOrchestrator(t)

			results, outcome, err := orch.RunUnder(t.Context(), coordinate)

			if outcome != tc.want || results != nil {
				t.Errorf("RunUnder = (%+v, %v), want (nil, %v)", results, outcome, tc.want)
			}
			if got := calls.Load(); got != 0 {
				t.Errorf("dumps = %d, want 0", got)
			}
			if tc.want == scheduler.OutcomeNone {
				if err == nil {
					t.Error("err = nil, want the counter fault: the request was not recorded")
				}
				requireQueueFault(t, rec, nil, scheduler.ExclusiveQueueName)
				return
			}
			if err != nil {
				t.Errorf("err = %v, want nil beside %v", err, tc.want)
			}
			requireQueueFault(t, rec, &tc.want, scheduler.ExclusiveQueueName)
		})
	}
}

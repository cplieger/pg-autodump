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
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// errSignalled is a plain tool error, as when a signal the runner did not
// report as the context's ended the tool.
var errSignalled = errors.New("ended by a signal (signal: killed)")

// knownGood is the previous dump's content, which no failure before the final
// rename may touch.
const knownGood = "KNOWN-GOOD"

// attemptSpec is the one database the attempt tests dump.
var attemptSpec = spec.DBSpec{Host: "h", Port: 5432, DBName: "app", User: "u"}

// attemptConn is attemptSpec's connection.
var attemptConn = Conn{Host: "h", Port: 5432, DBName: "app", User: "u"}

// lastSecond is the last second a timestamped dump name can hold.
var lastSecond = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

// serverFolder makes a DUMP_DIR, named with dirCanary, holding attemptSpec's
// server folder, and returns both paths.
func serverFolder(t *testing.T) (dumpDir, server string) {
	t.Helper()
	dumpDir = filepath.Join(t.TempDir(), dirCanary)
	server = filepath.Join(dumpDir, "h_5432")
	if err := os.MkdirAll(server, 0o700); err != nil {
		t.Fatal(err)
	}
	return dumpDir, server
}

// attempt runs attemptSpec's dump boundary, dumpTo, on pg under ctx with KEEP
// 1, so the dump's name is dumpDir/h_5432/app.dump.
func attempt(ctx context.Context, t *testing.T, pg PGTool, dumpDir string) Result {
	t.Helper()
	o := New(&Params{
		PG: pg, Logger: slog.New(slog.DiscardHandler), DumpDir: dumpDir, Specs: []spec.DBSpec{attemptSpec},
		DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: 1,
	})
	return o.dumpTo(ctx, testRoot(t, dumpDir), nil, &o.specs[0], attemptConn, o.now())
}

// stagingFails makes the next staged temp fail with err, after calling stop.
func stagingFails(t *testing.T, stop func(), err error) {
	t.Helper()
	real := newPendingFile
	t.Cleanup(func() { newPendingFile = real })
	newPendingFile = func(context.Context, *os.Root, string, ...filesafe.WriteOption) (*filesafe.PendingFile, error) {
		stop()
		return nil, err
	}
}

// stopCase is one failure site: arrange plants it in DUMP_DIR's server folder
// (or in p) and returns the boundary, which calls stop where the failure
// happens. reason, detail and cause are the result and whether its line
// carries err; a detail ending in "*" is a prefix. major is the server
// version the probe reports, noBackup marks a case that removes the server
// folder holding the previous dump, and after checks what else the case
// planted.
type stopCase struct {
	arrange  func(t *testing.T, server string, p *Params, stop func()) PGTool
	after    func(t *testing.T, server string)
	name     string
	reason   Reason
	detail   string
	major    int
	cause    bool
	noBackup bool
}

// stopAtProbe is a probe that passes after calling stop.
func stopAtProbe(stop func()) *fakePG {
	return &fakePG{probe: func(context.Context, Conn) (int, FailKind, error) {
		stop()
		return 18, FailNone, nil
	}}
}

// runStopCase runs tc through Run, with the stop landing at tc's failure when
// stopped is set, requires the previous dump untouched unless tc replaced it,
// and returns the result and the log.
func runStopCase(t *testing.T, tc *stopCase, stopped bool) (Result, *capture.Recorder) {
	t.Helper()
	dumpDir, server := serverFolder(t)
	if err := os.WriteFile(filepath.Join(server, "app.dump"), []byte(knownGood), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(deadlineCtx(t))
	defer cancel()
	stop := func() {}
	if stopped {
		stop = cancel
	}
	logger, rec := capture.New()
	p := Params{
		Logger: logger, DumpDir: dumpDir, Specs: []spec.DBSpec{attemptSpec},
		DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: 1,
	}
	p.PG = tc.arrange(t, server, &p, stop)
	res := New(&p).Run(ctx)[0]
	if !tc.noBackup {
		requireBackup(t, server)
	}
	if tc.after != nil {
		tc.after(t, server)
	}
	return res, rec
}

// requireBackup fails unless server's app.dump still holds knownGood.
func requireBackup(t *testing.T, server string) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(server, "app.dump")); err != nil || string(b) != knownGood {
		t.Errorf("previous dump = %q, %v; want %q kept", b, err, knownGood)
	}
}

// requireResult checks res and its line against reason, detail, cause and
// major, and that no detail names DUMP_DIR's path.
func requireResult(t *testing.T, res Result, rec *capture.Recorder, reason Reason, detail string, cause bool, major int) {
	t.Helper()
	prefix, isPrefix := strings.CutSuffix(detail, "*")
	if res.Reason != reason || (isPrefix && !strings.HasPrefix(res.Detail, prefix)) || (!isPrefix && res.Detail != detail) {
		t.Errorf("result = (%q, %q), want (%q, %q)", res.Reason, res.Detail, reason, detail)
	}
	if strings.Contains(res.Detail, dirCanary) {
		t.Errorf("detail %q names DUMP_DIR's path", res.Detail)
	}
	if res.Host != "h" || res.Port != 5432 || res.DBName != "app" || res.ServerVersion != major {
		t.Errorf("identity = (%q, %d, %q, %d), want (h, 5432, app, %d)", res.Host, res.Port, res.DBName, res.ServerVersion, major)
	}
	msg := "dump " + string(reason)
	requireCompletionLine(t, rec, msg)
	if _, ok := rec.AttrValue(capture.Message(msg), "err"); ok != cause {
		t.Errorf("err attribute on %q present = %v, want %v", msg, ok, cause)
	}
	if got, ok := rec.AttrValue(capture.Message(msg), "server_version"); ok != (major > 0) || (ok && got != fmt.Sprint(major)) {
		t.Errorf("server_version on %q = %q (present %v), want %d", msg, got, ok, major)
	}
}

// requireStopped checks that res is the stop's verdict with nothing of the
// failure it replaced: its detail is the reason, its line has no err, and a
// killed attempt logs no ERROR record.
func requireStopped(t *testing.T, res Result, rec *capture.Recorder, reason Reason, major int) {
	t.Helper()
	requireResult(t, res, rec, reason, string(reason), false, major)
	if n := rec.CountLevel(slog.LevelError, ""); reason == reasonKilled && n != 0 {
		t.Errorf("logged %d ERROR records after a stop, want none: %v", n, rec.Messages())
	}
}

// Every failure that does not stand reads killed once a stop ended its
// attempt, with no detail or cause of its own, and keeps its own result
// while the attempt's context is live.
func TestAStopSettlesEveryUnclassifiedFailure(t *testing.T) {
	stopAtProbeIn := func(_ *testing.T, _ string, _ *Params, stop func()) PGTool { return stopAtProbe(stop) }
	for _, tc := range []stopCase{
		{name: "a probe that could not start", arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{probe: func(context.Context, Conn) (int, FailKind, error) {
				stop()
				return 0, FailNone, errors.New("psql probe: start: permission denied")
			}}
		}, reason: reasonOther, detail: "psql probe: start: permission denied"},
		{name: "a probe a signal ended", arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{probe: func(context.Context, Conn) (int, FailKind, error) {
				stop()
				return 0, FailNone, errSignalled
			}}
		}, reason: reasonOther, detail: errSignalled.Error()},
		{name: "a refused DUMP_DIR", major: 18, arrange: func(t *testing.T, _ string, p *Params, stop func()) PGTool {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(p.DumpDir, link); err != nil {
				t.Fatal(err)
			}
			p.DumpDir = link
			return stopAtProbe(stop)
		}, reason: reasonMkdirFailed, detail: "DUMP_DIR: cannot set up the dump folder (it is a symbolic link); this database was not dumped"},
		{name: "a refused server folder", major: 18, arrange: func(t *testing.T, server string, _ *Params, stop func()) PGTool {
			if err := os.RemoveAll(server); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), server); err != nil {
				t.Fatal(err)
			}
			return stopAtProbe(stop)
		}, reason: reasonMkdirFailed, detail: "DUMP_DIR: cannot set up the server folder h_5432 (it is a symbolic link); this database was not dumped", noBackup: true},
		{name: "no dump name left", major: 18, arrange: func(t *testing.T, server string, p *Params, stop func()) PGTool {
			writeFile(t, filepath.Join(server, dumpNameAt("app", lastSecond)))
			p.Keep, p.Now = 2, func() time.Time { return lastSecond }
			return stopAtProbe(stop)
		}, after: func(t *testing.T, server string) {
			if b, err := os.ReadFile(filepath.Join(server, dumpNameAt("app", lastSecond))); err != nil || string(b) != "x" {
				t.Errorf("the last timestamped dump = %q, %v; want it kept", b, err)
			}
		}, reason: reasonOther, detail: errNoDumpName.Error()},
		{name: "a temp that could not be created", major: 18, arrange: func(t *testing.T, _ string, _ *Params, stop func()) PGTool {
			stagingFails(t, stop, fmt.Errorf("%w: %w", &filesafe.WriteError{Phase: filesafe.PhaseTempCreate}, syscall.EEXIST))
			return &fakePG{}
		}, reason: reasonOther, detail: "cannot create temp file: something already holds the name", cause: true},
		{name: "a plain pg_dump error", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{dump: func(context.Context, Conn, io.Writer) (int, string, error) {
				stop()
				return 0, "", errSignalled
			}}
		}, reason: reasonOther, detail: errSignalled.Error()},
		{name: "a failed stat of the staged file", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{dump: func(_ context.Context, _ Conn, w io.Writer) (int, string, error) {
				_ = w.(*os.File).Close()
				stop()
				return 0, "", nil
			}}
		}, reason: reasonOther, detail: "stat temp file: *", cause: true},
		{name: "a plain check error", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{verify: func(context.Context, *os.File) error {
				stop()
				return errSignalled
			}}
		}, reason: reasonOther, detail: "archive check failed: " + errSignalled.Error()},
		{name: "a commit that failed before the rename", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{verify: func(_ context.Context, f *os.File) error {
				stop()
				return f.Close()
			}}
		}, reason: reasonOther, detail: "DUMP_DIR: cannot finish the dump file (a filesystem error); the previous dump is kept", cause: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, rec := runStopCase(t, &tc, true)
			requireStopped(t, res, rec, reasonKilled, tc.major)
			res, rec = runStopCase(t, &tc, false)
			requireResult(t, res, rec, tc.reason, tc.detail, tc.cause, tc.major)
		})
	}

	t.Run("a stop before the temp is staged", func(t *testing.T) {
		res, rec := runStopCase(t, &stopCase{arrange: stopAtProbeIn}, true)
		requireStopped(t, res, rec, reasonKilled, 18)
	})

	t.Run("a stop after a clean check reaches the commit", func(t *testing.T) {
		var server string
		res, rec := runStopCase(t, &stopCase{arrange: func(_ *testing.T, s string, _ *Params, stop func()) PGTool {
			server = s
			return &fakePG{verify: func(context.Context, *os.File) error {
				stop()
				return nil
			}}
		}}, true)
		requireStopped(t, res, rec, reasonKilled, 18)
		if entries, err := os.ReadDir(server); err != nil || len(entries) != 1 {
			t.Errorf("server folder = %v, %v; want only the previous dump, no temp", entries, err)
		}
	})
}

// A failure whose evidence is its own stands over a stop that ended its
// attempt, and the previous dump is kept where nothing was published.
func TestAStopLeavesEveryStandingVerdict(t *testing.T) {
	survived := fmt.Errorf("%w: %w", context.Canceled, scheduler.ErrGroupSurvived)
	probeFails := func(major int, kind FailKind, err error) func(*testing.T, string, *Params, func()) PGTool {
		return func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{probe: func(context.Context, Conn) (int, FailKind, error) {
				stop()
				return major, kind, err
			}}
		}
	}
	refused := errors.New("dial tcp: connection refused")
	noSlot := errors.New("psql probe: the server has no free connection slot")
	for _, tc := range []stopCase{
		{name: "connect_error", arrange: probeFails(0, FailConnect, refused), reason: reasonConnectError, detail: "connect_error", cause: true},
		{name: "auth_error", arrange: probeFails(0, FailAuth, refused), reason: reasonAuthError, detail: "auth_error", cause: true},
		{name: "version_mismatch", arrange: probeFails(19, FailVersion, refused), reason: reasonVersionMismatch, detail: "version_mismatch", cause: true, major: 19},
		{name: "a psql group that survived", arrange: probeFails(0, FailNone, survived), reason: reasonOther, detail: "psql left a process that outlived SIGKILL", cause: true},
		{name: "a check psql failed on its own", arrange: probeFails(0, FailOther, noSlot), reason: reasonOther, detail: noSlot.Error()},
		{name: "pg_dump's own exit", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{dump: func(context.Context, Conn, io.Writer) (int, string, error) {
				stop()
				return 1, "pg_dump exited 1", nil
			}}
		}, reason: ReasonPGError, detail: "dump failed: pg_dump exited 1"},
		{name: "a pg_dump group that survived", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{dump: func(context.Context, Conn, io.Writer) (int, string, error) {
				stop()
				return 0, "", survived
			}}
		}, reason: reasonOther, detail: "pg_dump left a process that outlived SIGKILL", cause: true},
		{name: "an empty dump", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{dump: func(context.Context, Conn, io.Writer) (int, string, error) {
				stop()
				return 0, "", nil
			}}
		}, reason: reasonEmpty, detail: "dump produced an empty file"},
		{name: "the archive's refusal", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{verify: func(context.Context, *os.File) error {
				stop()
				return fmt.Errorf("%w: pg_restore --list exited 1", ErrUnreadableArchive)
			}}
		}, reason: reasonTruncated, detail: "pg_restore --list failed (TOC unreadable): pg_restore --list exited 1"},
		{name: "a pg_restore group that survived", major: 18, arrange: func(_ *testing.T, _ string, _ *Params, stop func()) PGTool {
			return &fakePG{verify: func(context.Context, *os.File) error {
				stop()
				return survived
			}}
		}, reason: reasonOther, detail: "pg_restore left a process that outlived SIGKILL", cause: true},
		{name: "a refusal at the dump's name", major: 18, arrange: func(t *testing.T, _ string, _ *Params, stop func()) PGTool {
			stagingFails(t, stop, fmt.Errorf("filesafe: %w", filesafe.ErrSymlinkTarget))
			return &fakePG{}
		}, reason: reasonRenameFailed, detail: replaceFailedDetail, cause: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stopped := range []bool{true, false} {
				res, rec := runStopCase(t, &tc, stopped)
				requireResult(t, res, rec, tc.reason, tc.detail, tc.cause, tc.major)
			}
		})
	}
}

// Each attempt is judged by its own context: the probe by its 10 s, read
// before its cancel, and the dump by a full DUMP_TIMEOUT that starts when the
// probe passes, whatever time the probe took.
func TestEachAttemptSettlesOnItsOwnContext(t *testing.T) {
	run := func(t *testing.T, pg PGTool) (Result, *capture.Recorder) {
		t.Helper()
		logger, rec := capture.New()
		res := New(&Params{
			PG: pg, Logger: logger, DumpDir: t.TempDir(), Specs: []spec.DBSpec{attemptSpec},
			DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: 1,
		}).Run(t.Context())
		return res[0], rec
	}

	t.Run("a dump has its full DUMP_TIMEOUT after a probe that took time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var left time.Duration
			res, rec := run(t, &fakePG{
				probe: func(context.Context, Conn) (int, FailKind, error) {
					time.Sleep(7 * time.Second)
					return 18, FailNone, nil
				},
				dump: func(ctx context.Context, _ Conn, _ io.Writer) (int, string, error) {
					deadline, _ := ctx.Deadline()
					left = time.Until(deadline)
					<-ctx.Done()
					return 0, "", errSignalled
				},
			})
			if left != 30*time.Second {
				t.Errorf("the dump started with %s left, want the full 30s", left)
			}
			requireStopped(t, res, rec, reasonTimeout, 18)
			if res.Duration != 37*time.Second {
				t.Errorf("duration = %s, want 37s from the probe's start", res.Duration)
			}
		})
	})

	t.Run("a probe has its own 10 s", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			slot := errors.New("psql probe: the server has no free connection slot")
			for _, tc := range []struct {
				err    error
				reason Reason
				detail string
				kind   FailKind
			}{
				{kind: FailNone, err: errSignalled, reason: reasonTimeout, detail: "timeout"},
				{kind: FailAuth, err: errors.New("psql probe: password authentication failed"), reason: reasonAuthError, detail: "auth_error"},
				{kind: FailOther, err: slot, reason: reasonOther, detail: slot.Error()},
			} {
				var left time.Duration
				res, rec := run(t, &fakePG{probe: func(ctx context.Context, _ Conn) (int, FailKind, error) {
					deadline, _ := ctx.Deadline()
					left = time.Until(deadline)
					<-ctx.Done()
					return 0, tc.kind, tc.err
				}})
				if left != 10*time.Second || res.Duration != 10*time.Second {
					t.Errorf("kind %v: the probe started with %s left and took %s, want 10s for both", tc.kind, left, res.Duration)
				}
				if res.Reason != tc.reason || res.Detail != tc.detail || t.Context().Err() != nil {
					t.Errorf("kind %v at the probe's deadline: result %q (%q), parent %v; want %q (%q) under a live parent", tc.kind, res.Reason, res.Detail, t.Context().Err(), tc.reason, tc.detail)
				}
				if detail, _ := rec.AttrValueExact(capture.Message("dump "+string(tc.reason)), "detail"); detail != tc.detail {
					t.Errorf("kind %v: the line's detail = %q, want %q", tc.kind, detail, tc.detail)
				}
				if _, ok := rec.AttrValue("dump timeout", "err"); ok {
					t.Errorf("kind %v: the timeout line carries err", tc.kind)
				}
			}
		})
	})

	t.Run("a probe that passed as its own deadline ended stays passed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			res, _ := run(t, &fakePG{probe: func(ctx context.Context, _ Conn) (int, FailKind, error) {
				<-ctx.Done()
				return 18, FailNone, nil
			}})
			if res.Reason != ReasonOK {
				t.Errorf("reason = %q (%q), want ok", res.Reason, res.Detail)
			}
		})
	})
}

// endsWhenGone is a context whose Err reads as past its deadline once the
// file gone reports as gone after it was there: an attempt that reads its
// context after removing that file is caught.
type endsWhenGone struct {
	context.Context
	gone func() bool
	mu   sync.Mutex
	seen bool
}

func (c *endsWhenGone) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.gone() {
		c.seen = true
		return nil
	}
	if c.seen {
		return context.DeadlineExceeded
	}
	return nil
}

// The dump's verdict and duration come before its cleanup: a context that
// reads as ended once the temp is removed, or a clock that jumps once the temp
// or a pruned dump is gone, changes neither.
func TestADumpSettlesBeforeItsCleanup(t *testing.T) {
	start := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	orch := func(pg PGTool, dumpDir string, keep int, gone func() bool) *Orchestrator {
		return New(&Params{
			PG: pg, Logger: slog.New(slog.DiscardHandler), DumpDir: dumpDir, Specs: []spec.DBSpec{attemptSpec},
			DumpTimeout: 30 * time.Second, Concurrency: 1, Keep: keep,
			Now: func() time.Time {
				if gone() {
					return start.Add(time.Hour)
				}
				return start.Add(5 * time.Second)
			},
		})
	}

	t.Run("a live failure and its temp's removal", func(t *testing.T) {
		dumpDir, server := serverFolder(t)
		noTemp := func() bool {
			entries, err := os.ReadDir(server)
			return err == nil && len(entries) == 0
		}
		pg := &fakePG{dump: func(ctx context.Context, _ Conn, w io.Writer) (int, string, error) {
			_, _ = io.WriteString(w, "partial")
			if err := ctx.Err(); err != nil || noTemp() {
				t.Errorf("at the dump: context %v, temp gone %v; want a live context with the temp staged", err, noTemp())
			}
			return 0, "", errSignalled
		}}
		ctx := &endsWhenGone{Context: deadlineCtx(t), gone: noTemp}
		o := orch(pg, dumpDir, 1, noTemp)
		res := o.dumpTo(ctx, testRoot(t, dumpDir), nil, &o.specs[0], attemptConn, start)
		if res.Reason != reasonOther || res.Detail != errSignalled.Error() || res.Duration != 5*time.Second {
			t.Errorf("result = (%q, %q, %s), want (other, %q, 5s): read before the temp's removal", res.Reason, res.Detail, res.Duration, errSignalled)
		}
		if !noTemp() || ctx.Err() == nil {
			t.Errorf("after the attempt: temp gone %v, context %v; want the temp removed and the context ended", noTemp(), ctx.Err())
		}
	})

	t.Run("a good dump and its prune", func(t *testing.T) {
		dumpDir, server := serverFolder(t)
		oldest := filepath.Join(server, "app.20260101T000000Z.dump")
		writeFile(t, oldest)
		writeFile(t, filepath.Join(server, "app.20260102T000000Z.dump"))
		pruned := func() bool {
			_, err := os.Stat(oldest)
			return errors.Is(err, os.ErrNotExist)
		}
		o := orch(&fakePG{}, dumpDir, 2, pruned)
		res := o.dumpTo(deadlineCtx(t), testRoot(t, dumpDir), nil, &o.specs[0], attemptConn, start)
		if res.Reason != ReasonOK || res.Duration != 5*time.Second {
			t.Errorf("result = (%q, %s), want (ok, 5s): timed before the prune", res.Reason, res.Duration)
		}
		if !pruned() {
			t.Error("the oldest dump was not pruned, so this case checks nothing")
		}
	})
}

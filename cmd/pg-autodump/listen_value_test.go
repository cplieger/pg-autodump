package main

import (
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/cplieger/go/slogx/capture"
)

// TestServeNeverLogsARejectedListenAddr pins that a LISTEN_ADDR the
// listener cannot bind is named by its setting in serve's own log lines,
// never by its value: an operator can paste a credential into the wrong
// variable, and the open-mode warning and the bind failure both reach the
// log. Every attribute of every line is inspected except the bind failure's
// err, httpserver's listener error, whose rendering is httpserver's to keep
// value-free. Not t.Parallel: os.Stderr and slog's default are process-global.
func TestServeNeverLogsARejectedListenAddr(t *testing.T) {
	const canary = "pasted-credential-canary"
	env := lookupFrom(map[string]string{
		"DB_SPECS":    "h:db:u",
		"DUMP_DIR":    t.TempDir(),
		"LISTEN_ADDR": canary,
	})
	var code int
	out := stderrOf(t, func() { code = run([]string{"pg-autodump", "serve"}, env) })
	if code != 1 {
		t.Fatalf("serve with an unbindable LISTEN_ADDR = %d, want 1; log:\n%s", code, out)
	}
	for _, msg := range []string{"bind failed", "POST /api/dumps/run is unauthenticated"} {
		if !hasLineWith(out, msg, "setting=LISTEN_ADDR") {
			t.Errorf("no %q line names setting=LISTEN_ADDR, so this test checks nothing; log:\n%s", msg, out)
		}
	}
	for line := range strings.Lines(out) {
		attrs, ok := logfmtAttrs(line)
		if !ok {
			t.Errorf("log line is not logfmt, so its attributes cannot be checked: %s", line)
			continue
		}
		for _, a := range attrs {
			if a[0] == "err" && attrValue(attrs, "msg") == "bind failed" {
				continue
			}
			if strings.Contains(a[1], canary) {
				t.Errorf("log attribute %s carries the rejected value: %s", a[0], line)
			}
		}
	}
}

// logfmtAttrs splits one slog text-handler line into its key/value pairs,
// unquoting a quoted value; ok is false for a line that is not that shape.
func logfmtAttrs(line string) (attrs [][2]string, ok bool) {
	rest := strings.TrimRight(line, "\n")
	for rest != "" {
		key, after, found := strings.Cut(rest, "=")
		if !found || key == "" || strings.ContainsAny(key, " \"") {
			return nil, false
		}
		var val string
		if strings.HasPrefix(after, `"`) {
			q, err := strconv.QuotedPrefix(after)
			if err != nil {
				return nil, false
			}
			val, _ = strconv.Unquote(q)
			after = after[len(q):]
		} else {
			val, after, _ = strings.Cut(after, " ")
			after = " " + after
		}
		attrs = append(attrs, [2]string{key, val})
		rest = strings.TrimPrefix(after, " ")
	}
	return attrs, true
}

func attrValue(attrs [][2]string, key string) string {
	for _, a := range attrs {
		if a[0] == key {
			return a[1]
		}
	}
	return ""
}

func hasLineWith(out string, subs ...string) bool {
	for line := range strings.Lines(out) {
		all := true
		for _, s := range subs {
			all = all && strings.Contains(line, s)
		}
		if all {
			return true
		}
	}
	return false
}

// stderrOf runs fn with os.Stderr redirected to a pipe and returns what fn
// wrote there. The pipe is drained while fn runs, so a large write cannot
// block it, and a panic or t.Fatal in fn still closes it. slog's and log's
// globals, which runServer points at the pipe, are restored when the test
// ends. Not for parallel tests: os.Stderr is process-global.
func stderrOf(t *testing.T, fn func()) string {
	t.Helper()
	capture.SwapDefault(t, slog.Default())
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	orig := os.Stderr
	os.Stderr = w
	func() {
		defer func() {
			os.Stderr = orig
			if err := w.Close(); err != nil {
				t.Error(err)
			}
		}()
		fn()
	}()
	return string(<-done)
}

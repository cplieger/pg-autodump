// Package config is the single environment-reading layer: os.Getenv appears
// nowhere else in the codebase. Every tunable is a typed Config field
// populated once at startup by Load and never mutated; strict variants
// return the parse result to Load, which owns this app's warning policy
// (the warnings Load returns accumulate and are logged once at startup, not
// mid-parse). No database password is ever a Config field — pg_dump reads
// .pgpass (or PGPASSWORD) itself. The lone secret this package holds is
// AuthToken (AUTH_TOKEN); Load records no warning for it and no caller logs
// it. envx itself logs envx.secret.key_ignored during Load when AUTH_TOKEN and
// AUTH_TOKEN_FILE are both set, even to the empty string, naming the two
// variables and no value.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/pathinside"
	"github.com/cplieger/go/textsafe"
	"github.com/cplieger/pg-autodump/internal/spec"
)

// Defaults for every tunable.
const (
	defaultListenAddr   = ":9472"
	defaultDumpDir      = "/dumps"
	defaultPGPassFile   = "/secrets/.pgpass"
	defaultDumpTimeout  = 300 * time.Second
	minDumpTimeout      = 10 * time.Second
	defaultConcurrency  = 2
	DefaultDumpInterval = 24 * time.Hour
	defaultDumpKeep     = 7       // retained timestamped copies per DB; set 1 for a single stable <dbname>.dump (overwrite)
	defaultFreeKBWarn   = 1 << 20 // 1 GiB
	shutdownSlack       = 15 * time.Second
)

// Config is the fully-typed, validated runtime configuration.
type Config struct {
	ListenAddr      string
	AllowedHosts    string // ALLOWED_HOSTS value, unparsed; a malformed entry never fails Load
	DumpDir         string
	PGPassFile      string
	AuthToken       masked.Secret // AUTH_TOKEN bearer for POST /api/dumps/run; zero refuses every request to it
	Specs           []spec.DBSpec
	DumpTimeout     time.Duration
	DumpConcurrency int
	DumpInterval    time.Duration // DUMP_INTERVAL, default 24h; "off" disables the built-in timer (external trigger only)
	DumpKeep        int           // DUMP_KEEP, default 7; 1 = single stable <dbname>.dump, >1 = N timestamped copies retained
	ShutdownTimeout time.Duration // SHUTDOWN_TIMEOUT, Go duration; default DUMP_TIMEOUT+15s
	FreeKBWarn      int64
}

// Warning is a non-fatal configuration note (e.g. a clamped value) for the
// caller to log. Warnings never abort startup.
type Warning string

// Load reads configuration from lookupenv (os.LookupEnv in production) and
// returns the typed Config, non-fatal warnings and an error. An absent setting
// takes its default silently. A malformed or out-of-range value falls back to
// its default, a DUMP_TIMEOUT between 1 second and the minimum is clamped to
// it, and a negative DUMP_INTERVAL disables the timer, each with a warning.
// Fatal: a DUMP_DIR with a ".." path component, a DUMP_KEEP outside 1 to
// math.MaxInt (the default could prune copies the operator meant to keep), and
// a token from the selected source that is blank or cannot be read or sent.
func Load(lookupenv func(string) (string, bool)) (Config, []Warning, error) {
	if lookupenv == nil {
		lookupenv = os.LookupEnv
	}
	var w warnings
	src := envx.Source{Lookup: lookupenv}
	dumpDir, dumpDirErr := loadDumpDir(src.String(envx.K("DUMP_DIR")))
	cfg := Config{
		ListenAddr:   ListenAddr(lookupenv),
		AllowedHosts: src.String(envx.K("ALLOWED_HOSTS")),
		DumpDir:      dumpDir,
		PGPassFile:   firstNonEmpty(src.String(envx.K("PGPASSFILE")), defaultPGPassFile),
	}

	// Each token is validated independently in internal/spec; a malformed one
	// becomes an Invalid spec the orchestrator reports and skips.
	cfg.Specs = spec.Parse(src.String(envx.K("DB_SPECS")))

	cfg.DumpTimeout = loadDumpTimeout(src, &w)
	cfg.DumpConcurrency = loadPositiveInt(src, envx.K("DUMP_CONCURRENCY"), defaultConcurrency, &w)
	cfg.DumpInterval = loadInterval(src, &w)
	dumpKeep, dumpKeepErr := loadDumpKeep(src)
	cfg.DumpKeep = dumpKeep
	cfg.FreeKBWarn = loadFreeKB(src, &w)
	cfg.ShutdownTimeout = loadShutdownTimeout(src, cfg.DumpTimeout, &w)

	token, tokenErr := loadAuthToken(src)
	cfg.AuthToken = token

	return cfg, w, errors.Join(dumpDirErr, dumpKeepErr, tokenErr)
}

// ListenAddr resolves LISTEN_ADDR alone, with its default, so the health
// probe can find the listener without reading any other setting, the token
// file included.
func ListenAddr(lookupenv func(string) (string, bool)) string {
	return httpserver.ListenAddr(envx.Source{Lookup: lookupenv}.String(envx.K("LISTEN_ADDR")), defaultListenAddr)
}

// warnings accumulates non-fatal notes; the addf helper keeps call sites terse.
// A note names the setting, the form it wants and what is used instead, never
// the value: an operator can paste a credential into the wrong variable, and
// these notes reach the log.
type warnings []Warning

func (w *warnings) addf(format string, args ...any) {
	*w = append(*w, Warning(fmt.Sprintf(format, args...)))
}

// loadDumpDir resolves DUMP_DIR. An unset value uses the default. A value
// with a ".." path component is fatal: silently relocating backups to the
// default would hide that the operator's chosen directory was ignored. The
// check is per path component on the value as written (pathinside.HasDotDot),
// so a name merely containing dots (e.g. "/dumps/a..b") is accepted.
func loadDumpDir(v string) (string, error) {
	if v == "" {
		return defaultDumpDir, nil
	}
	if pathinside.HasDotDot(v) {
		return "", fmt.Errorf(`DUMP_DIR must not contain a ".." path component, and component %d is one, `+
			"so pg-autodump refuses to start. Set a directory without path traversal", dotDotPosition(v))
	}
	return v, nil
}

// dotDotPosition is the one-based position of p's first ".." among its
// non-empty "/"-separated components, the split pathinside.HasDotDot makes on
// Linux; 0 when there is none.
func dotDotPosition(p string) int {
	n := 0
	for c := range strings.SplitSeq(filepath.ToSlash(p), "/") {
		if c == "" {
			continue
		}
		n++
		if c == ".." {
			return n
		}
	}
	return 0
}

// loadDumpKeep reads DUMP_KEEP, the count of dumps a run keeps and so of
// those it deletes. Absent takes the default; any other value that is not a
// positive integer stops the start, since pruning to the default would delete
// copies the operator meant to keep. A set but blank value stops the start
// too: an empty compose substitution would otherwise default to 7 and prune
// the copies beyond it.
func loadDumpKeep(src envx.Source) (int, error) {
	if _, set := src.Lookup("DUMP_KEEP"); !set {
		return defaultDumpKeep, nil
	}
	n, ok, err := src.IntStrict(envx.K("DUMP_KEEP"))
	if err != nil || !ok || n < 1 {
		return 0, errors.New("DUMP_KEEP is not a positive integer, so pg-autodump refuses to start rather than prune to the default. " +
			"Set the number of dumps to keep per database, or remove the setting to keep 7")
	}
	return n, nil
}

// maxDumpTimeoutSecs is the longest DUMP_TIMEOUT whose duration, with the
// shutdown slack added, fits a time.Duration.
const maxDumpTimeoutSecs = (math.MaxInt64 - int64(shutdownSlack)) / int64(time.Second)

func loadDumpTimeout(src envx.Source, w *warnings) time.Duration {
	secs, ok, err := src.IntStrict(envx.K("DUMP_TIMEOUT"))
	switch {
	case err != nil:
		w.addf("DUMP_TIMEOUT is not a positive integer of seconds, so the default %s is used", defaultDumpTimeout)
		return defaultDumpTimeout
	case !ok:
		return defaultDumpTimeout
	case secs <= 0:
		w.addf("DUMP_TIMEOUT is not a positive integer of seconds, so the default %s is used", defaultDumpTimeout)
		return defaultDumpTimeout
	case int64(secs) > maxDumpTimeoutSecs:
		w.addf("DUMP_TIMEOUT is above the longest supported, %d seconds, so the default %s is used", maxDumpTimeoutSecs, defaultDumpTimeout)
		return defaultDumpTimeout
	case time.Duration(secs)*time.Second < minDumpTimeout:
		w.addf("DUMP_TIMEOUT is below the minimum of %s, so it is clamped to %s", minDumpTimeout, minDumpTimeout)
		return minDumpTimeout
	default:
		return time.Duration(secs) * time.Second
	}
}

func loadPositiveInt(src envx.Source, key envx.Key, def int, w *warnings) int {
	n, ok, err := src.IntStrict(key)
	switch {
	case err != nil:
		w.addf("%s is not a positive integer, so the default %d is used", key.String(), def)
		return def
	case !ok:
		return def
	case n < 1:
		w.addf("%s is not a positive integer, so the default %d is used", key.String(), def)
		return def
	default:
		return n
	}
}

var dumpIntervalKey = envx.K("DUMP_INTERVAL")

func loadInterval(src envx.Source, w *warnings) time.Duration {
	// Matches the sibling schedulers: the built-in timer runs by default;
	// "off"/"disabled"/a zero duration hands scheduling to an external
	// trigger. The off/disabled sentinels and negative-disables policy are
	// this app's own (scheduler.ParseInterval maps negative to default, not
	// disabled), so the sentinel check reads the raw value directly.
	switch strings.ToLower(strings.TrimSpace(src.String(dumpIntervalKey))) {
	case "off", "disabled":
		return 0
	}
	d, ok, err := src.DurationStrict(dumpIntervalKey)
	switch {
	case err != nil:
		w.addf("DUMP_INTERVAL is not a Go duration such as 24h, so the default %s is used. Set \"off\" to disable the built-in timer", DefaultDumpInterval)
		return DefaultDumpInterval
	case !ok:
		return DefaultDumpInterval
	case d < 0:
		w.addf("DUMP_INTERVAL is negative, so the built-in timer is disabled. Use a positive duration or \"off\"")
		return 0
	case d == 0:
		return 0
	default:
		return d
	}
}

// loadFreeKB reads DUMP_FREE_KB_WARN via IntStrict; int is 64-bit on both
// supported platforms, so the range matches ParseInt(v, 10, 64).
func loadFreeKB(src envx.Source, w *warnings) int64 {
	kb, ok, err := src.IntStrict(envx.K("DUMP_FREE_KB_WARN"))
	switch {
	case err != nil:
		w.addf("DUMP_FREE_KB_WARN is not a non-negative integer of KB, so the default %d is used", defaultFreeKBWarn)
		return defaultFreeKBWarn
	case !ok:
		return defaultFreeKBWarn
	case kb < 0:
		w.addf("DUMP_FREE_KB_WARN is not a non-negative integer of KB, so the default %d is used", defaultFreeKBWarn)
		return defaultFreeKBWarn
	default:
		return int64(kb)
	}
}

// loadShutdownTimeout reads SHUTDOWN_TIMEOUT as a Go duration. Unset falls
// back to the derived DumpTimeout+shutdownSlack; a malformed or non-positive
// value warns and uses the same derived value. A value below DUMP_TIMEOUT is
// honoured but warned about, since it lets the drain kill an in-flight dump.
func loadShutdownTimeout(src envx.Source, dumpTimeout time.Duration, w *warnings) time.Duration {
	derived := dumpTimeout + shutdownSlack
	timeout, ok, err := src.DurationStrict(envx.K("SHUTDOWN_TIMEOUT"))
	switch {
	case err != nil:
		w.addf("SHUTDOWN_TIMEOUT is not a positive Go duration such as 2m, so the derived %s is used", derived)
		return derived
	case !ok:
		return derived
	case timeout <= 0:
		w.addf("SHUTDOWN_TIMEOUT is not a positive Go duration such as 2m, so the derived %s is used", derived)
		return derived
	}
	if timeout < dumpTimeout {
		w.addf("SHUTDOWN_TIMEOUT is below DUMP_TIMEOUT, so the shorter timeout is used and an in-flight dump may be killed on shutdown. " +
			"Set it to at least DUMP_TIMEOUT to let the dump finish")
	}
	return timeout
}

func firstNonEmpty(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// errTokenNotToken68 marks a configured token outside token68, the only
// form the server's bearer reader (textsafe.BearerCredential) accepts, so no
// request could match it.
var errTokenNotToken68 = errors.New("not a token68 bearer token")

// loadAuthToken reads AUTH_TOKEN through envx, AUTH_TOKEN_FILE included;
// both unset is the zero Secret. It refuses a blank token from the selected
// source, and a token outside token68 (textsafe.IsToken68), which the
// server's bearer reader never accepts, so the server would start and refuse
// every trigger; the error names the setting the token came from and the
// fix, never the value.
func loadAuthToken(src envx.Source) (masked.Secret, error) {
	token, source, err := src.SecretWithSource(envx.K("AUTH_TOKEN"))
	if _, missing := errors.AsType[*envx.MissingError](err); missing {
		return masked.Secret{}, nil
	}
	if source == envx.SecretSourceEnv && errors.Is(err, envx.ErrBlankSecret) {
		// With AUTH_TOKEN_FILE unset, a blank AUTH_TOKEN is refused rather
		// than read as no token, so the error names the way to keep the
		// trigger off.
		return masked.Secret{}, fmt.Errorf("AUTH_TOKEN is set but holds no visible character (%w); unset AUTH_TOKEN to keep the HTTP trigger off, or set it to the token", err)
	}
	if err != nil {
		return masked.Secret{}, err
	}
	if !textsafe.IsToken68(token.Reveal()) {
		if source == envx.SecretSourceFile {
			// AUTH_TOKEN_FILE wins over AUTH_TOKEN, so AUTH_TOKEN cannot
			// override the file it names; the message says so for an
			// operator who also set AUTH_TOKEN.
			return masked.Secret{}, fmt.Errorf("the AUTH_TOKEN_FILE contents are refused: %w; AUTH_TOKEN_FILE wins over AUTH_TOKEN, so fix the token in the file: use one or more of A-Z, a-z, 0-9 and - . _ ~ + /, optionally followed by = signs, such as the output of openssl rand -hex 32", errTokenNotToken68)
		}
		return masked.Secret{}, fmt.Errorf("AUTH_TOKEN is refused: %w; use one or more of A-Z, a-z, 0-9 and - . _ ~ + /, optionally followed by = signs, such as the output of openssl rand -hex 32", errTokenNotToken68)
	}
	return token, nil
}

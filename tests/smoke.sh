#!/bin/sh
# Build-time smoke test for the pg-autodump image's tini and PostgreSQL client
# payloads.
#
# Runs in the Dockerfile `test` stage, so the centralized `ci / validate`
# docker build-ability gate executes it on every PR and push (the final image
# stage depends on this stage's marker). Catches a tini that does not run at
# /sbin/tini, the ENTRYPOINT's path, and for the PostgreSQL client tools built
# from source a binary that does not run (one missing a runtime library fails
# its --version run), a wrong release and a missing or version-drifted embedded
# SBOM fragment. The app binary
# itself is covered by the runtime image-smoke harness (tests/image-smoke.*),
# which boots the final image and waits for its HEALTHCHECK.
#
# Run locally:  sh tests/smoke.sh   (needs tini at /sbin/tini or $TINI_BIN;
# set PG_EXPECTED_VERSION=<X.Y> to also run the exact-version and SBOM checks —
# the fragment only exists in-image, so a bare local run skips them)
set -eu

fail=0
log() { printf '%s\n' "$*"; }
err() { printf '%s\n' "$*" >&2; }

TINI_BIN="${TINI_BIN:-/sbin/tini}"

# 1. Alpine's tini is where the ENTRYPOINT names it, and runs.
if ! ver=$("$TINI_BIN" --version 2>&1); then
  err "FAIL: '$TINI_BIN --version' did not run"
  err "$ver"
  fail=1
fi

# 2. The PostgreSQL client tools pg-autodump runs (internal/pg requiredBins,
#    plus pg_dumpall) are present and run, which proves every library they
#    link is in the image, and each reports the pinned PG_VERSION. A tool
#    prints "<name> (PostgreSQL) <version>"; the trailing end-of-line anchor
#    keeps 19.1 from passing for 19.10.
for tool in pg_dump pg_dumpall pg_restore psql; do
  if ! tver=$("$tool" --version 2>&1); then
    err "FAIL: '$tool --version' did not run"
    err "$tver"
    fail=1
    continue
  fi
  if [ -n "${PG_EXPECTED_VERSION:-}" ] \
    && ! printf '%s\n' "$tver" | head -n 1 | grep -qx "$tool (PostgreSQL) ${PG_EXPECTED_VERSION}"; then
    err "FAIL: $tool version mismatch: expected ${PG_EXPECTED_VERSION}, got: $(printf '%s\n' "$tver" | head -n 1)"
    fail=1
  fi
done

# 3. The PostgreSQL client's SBOM fragment (Dockerfile pg-builder stage) ships,
#    names the component and carries the ARG-derived version (a hardcoded one
#    would drift silently on the next Renovate bump). BusyBox has no jq, so
#    assert shape with grep instead.
if [ -n "${PG_EXPECTED_VERSION:-}" ]; then
  pgsbom=/usr/share/sbom/postgresql.cdx.json
  if [ ! -s "$pgsbom" ]; then
    err "FAIL: embedded SBOM fragment missing or empty: $pgsbom"
    fail=1
  else
    if [ "$(head -c 1 "$pgsbom")" != "{" ] || [ "$(tail -c 2 "$pgsbom")" != "}" ]; then
      err "FAIL: PostgreSQL SBOM fragment is not a JSON object (bad first/last byte)"
      fail=1
    fi
    grep -q '"name": "postgresql"' "$pgsbom" || {
      err "FAIL: PostgreSQL SBOM fragment missing component: postgresql"
      fail=1
    }
    grep -qF "\"version\": \"${PG_EXPECTED_VERSION}\"" "$pgsbom" || {
      err "FAIL: PostgreSQL SBOM fragment version is not ${PG_EXPECTED_VERSION} (ARG wiring broken?)"
      fail=1
    }
  fi
else
  log "note: PG_EXPECTED_VERSION unset - skipping PostgreSQL version and SBOM checks (local run)"
fi

[ "$fail" -eq 0 ] && log "pg-autodump image smoke: ok"
exit "$fail"

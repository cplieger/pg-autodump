# Contributing to pg-autodump

The [shared rules](https://github.com/cplieger/.github/blob/main/CONTRIBUTING.md) for commits, releases, synced files and checks apply here.

## Rules

- A change to how pg-autodump runs `pg_dump`, `pg_restore` or `psql`, or to what a failed cycle reports, needs the matching assertion in `tests/image-smoke.conf`. The Go tests use fake clients, so they pass while the shipped binaries fail.
- A package the Dockerfile's `base` stage adds, its dependencies included, needs its name on a line of `licenses/APK-MANIFEST`. The build fails when a package is installed but not listed, listed but not installed, or has no license text.
- The PostgreSQL client tools are built from the source release `ARG PG_VERSION` names in the Dockerfile. Renovate moves it with the official `postgres` image's tags, and `scripts/repin-sha.sh` recomputes `PG_SHA256` in the same commit.
- The smoke test's server major, the license text and the SBOM fragment all follow from `PG_VERSION`. A new major also changes the server range in `README.md`'s requirements.
- A library the build links needs its runtime package in the `base` stage's `apk add`. The build-time `tests/smoke.sh` catches a missing one by running each tool.
- `grafana-dashboard.json` reads series names and labels as text, so update the dashboard with any rename. A test in `internal/obs` fails when a panel reads a series or label pg-autodump does not serve.
- Other `internal/obs` dashboard tests fail when a rule in `alerts/promql.yaml` has no Needs attention tile, or when the dump age colour stops matching twice the default `DUMP_INTERVAL`.
- Save a dashboard change made in the Grafana UI with Export, then Export as code, choosing the V2 Resource model.

## Checks

When you change `internal/spec`, fuzz both of its targets. Pull-request CI runs only their seed inputs:

```sh
go test ./internal/spec -run '^$' -fuzz '^FuzzParse$' -fuzztime 30s
go test ./internal/spec -run '^$' -fuzz '^FuzzParseSpecsDedupeKeyInjective$' -fuzztime 30s
```

## Releases

A change to `grafana-dashboard.json` takes `fix:` or `feat:`. Under `chore:` or `docs:` it replaces the dashboard's OCI artifact at the current version tags, and the GitHub Release keeps the old file.

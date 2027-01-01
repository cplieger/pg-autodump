# Security

This page covers what pg-autodump can reach, the hardened compose settings, the backup role's limits and the image, for readers who want to tighten a deployment.

## What it can reach

pg-autodump connects to your databases over the network as an ordinary PostgreSQL client. It needs no Docker socket and no root. It needs only network access to the databases, a read-only `.pgpass` or `PGPASSWORD`, and a writable `/dumps`. If the container is compromised, an attacker can read the databases through the backup role and change the files under `/dumps`. Give it only the network access and mounts it needs.

- Passwords live in `.pgpass` or `PGPASSWORD`, never on a command line or in the log. `pg_dump` runs with `--no-password`, so it never waits for a prompt.
- `DB_SPECS` is checked once at start. Each value is passed as a long option such as `--dbname=` or `--username=`, so a value can never be read as a flag. No shell is ever started.
- `POST /api/dumps/run` runs only for a request carrying the token `AUTH_TOKEN` or `AUTH_TOKEN_FILE` sets. With neither set it refuses every request, and pg-autodump logs a warning at every start. A holder of the token can at most write another dump made by the read-only role into the volume.
- The `POST /api/dumps/run` answer never carries `pg_dump` or `pg_restore` error text, so a token holder sees no schema or table names.
- `GET /api/openapi.json`, `GET /api/version`, `GET /api/reference` and `GET /.well-known/api-catalog` need no token. They describe the API and hold no database name, host or setting value.
- `GET /healthz`, `GET /readyz` and `GET /metrics` need no token. `/readyz` opens at most one connection to each database server every 5 seconds, however often it is asked. `/metrics` shows database names and the host and port of each server, so publish the port only to your network.

## Hardened compose settings

The image runs as a non-root user. Add these lines to the service in `compose.yaml`. [Hardening a compose file](https://github.com/cplieger/docs/blob/main/docs/hardening.md) explains each setting.

```yaml
    read_only: true
    cap_drop: ["ALL"]
    security_opt: ["no-new-privileges:true"]
    tmpfs:
      - "/tmp:size=16m,mode=1777"
```

pg-autodump writes to two places. `/dumps` holds the dumps, the temporary file of each dump until it is checked, and the last-run record. `/tmp/pg-autodump` holds the run lock, which keeps two runs in one container from overlapping, and the count of runs asked for while one is going. With `read_only: true`, the 16 MB `/tmp` tmpfs is required for those two files only. Without a writable `/tmp`, the server refuses to start and `run` exits `1`. Mode 1777 lets the non-root user write to it. Health needs no folder, because the server keeps its verdict in memory and `/healthz` serves it from there.

## The backup role

`pg_read_all_data`, in PostgreSQL 14 and later, grants read access to every ordinary table, view and sequence, which is what a dump needs. It has these limits:

- Large objects in `pg_largeobject` are not covered by `pg_read_all_data` ([BUG #19379](https://www.postgresql.org/message-id/r5a3aqlrrqen2snktdmx5tjeoakp3hmbektlqmeqhij3fqqez4@zmx3bdscipny)). A database that uses them needs a role that owns them, a superuser, or the server setting `lo_compat_privileges`.
- Tables with row-level security need the `BYPASSRLS` attribute on the role. A superuser grants it, and it is more than read-only. Without it, `pg_dump` fails on those tables with `pg_error`.
- The role belongs to the whole server and can only read. Application updates do not change it, but a fresh data directory drops it, so create it again after one.
- A dump holds `ACCESS SHARE` locks on the tables it reads, so schedule dumps outside heavy schema changes and migrations.
- On PostgreSQL 13 and older, grant `SELECT` on all tables and `USAGE` on each schema instead.

## What the image contains

The image is Alpine Linux with the PostgreSQL client tools `pg_dump`, `pg_dumpall`, `pg_restore`, `psql` and libpq. They are built from the PostgreSQL source release the Dockerfile's `PG_VERSION` names, checked against a SHA256 sum. `pg_dump` dumps servers back to version 9.2 and only up to its own major version, so this image dumps PostgreSQL 9.2 up to that major. `pg_dump --version` in the container shows it. A newer server is reported as `version_mismatch` with a clear message.

The client tools need a C library, which is why the image is Alpine rather than distroless. They are built from source because Alpine packages one PostgreSQL major at a time under a name that carries the major. The image could not follow a new major until Alpine shipped it.

The build enables only what a dump client uses: TLS through OpenSSL, the gzip, lz4 and zstd dump compression methods, and readline for `psql`. Kerberos (GSSAPI), LDAP, PAM and ICU are left out, so their libraries are not in the image. Renovate moves `PG_VERSION` to each new PostgreSQL release, patch releases included.

`tini`, from Alpine's own package, runs as process 1.

[Renovate](https://github.com/renovatebot/renovate) updates the dependencies, and the base images are pinned by digest. Each image carries a signed SBOM and the build provenance Docker records. [Reading the software bill of materials](https://github.com/cplieger/docs/blob/main/docs/images.md#reading-the-software-bill-of-materials) and [Checking with the GitHub CLI](https://github.com/cplieger/docs/blob/main/docs/images.md#checking-with-the-github-cli) show how to check the SBOM.

| Dependency | Source |
| --- | --- |
| golang | [Go](https://hub.docker.com/_/golang) |
| alpine | [Alpine](https://hub.docker.com/_/alpine) |
| postgresql | [PostgreSQL](https://www.postgresql.org/ftp/source/) |
| github.com/cplieger/go/core/filesafe | [GitHub](https://github.com/cplieger/go/tree/dev/core/filesafe) |
| github.com/cplieger/go/core/envx | [GitHub](https://github.com/cplieger/go/tree/dev/core/envx) |
| github.com/cplieger/go/core/errcode | [GitHub](https://github.com/cplieger/go/tree/dev/core/errcode) |
| github.com/cplieger/go/health/v2 | [GitHub](https://github.com/cplieger/go/tree/dev/health) |
| github.com/cplieger/go/keyenc | [GitHub](https://github.com/cplieger/go/tree/dev/keyenc) |
| github.com/cplieger/go/core/masked | [GitHub](https://github.com/cplieger/go/tree/dev/core/masked) |
| github.com/cplieger/go/core/pathinside | [GitHub](https://github.com/cplieger/go/tree/dev/core/pathinside) |
| github.com/cplieger/go/scheduler/v3 | [GitHub](https://github.com/cplieger/go/tree/dev/scheduler) |
| github.com/cplieger/go/core/slogx | [GitHub](https://github.com/cplieger/go/tree/dev/core/slogx) |
| github.com/cplieger/go/core/textsafe | [GitHub](https://github.com/cplieger/go/tree/dev/core/textsafe) |
| github.com/cplieger/go/httpserver/v3 | [GitHub](https://github.com/cplieger/go/tree/dev/httpserver) |
| github.com/cplieger/go/httpwire | [GitHub](https://github.com/cplieger/go/tree/dev/httpwire) |
| github.com/cplieger/go/measure/v3 | [GitHub](https://github.com/cplieger/go/tree/dev/measure) |

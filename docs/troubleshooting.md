# Troubleshooting

This page lists the commonest failures pg-autodump reports, with the fix for each, for readers whose dumps fail or whose container shows unhealthy. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) says what the healthcheck proves.

The README's [Troubleshooting](../README.md#troubleshooting) covers `auth_error`, `connect_error`, an unwritable `DUMP_DIR` and a refused `Host`.

## A dump fails

Each failed dump logs a `dump <result>` line for its database. [How it works](how-it-works.md#results) lists every result.

- `dump version_mismatch` means the server's major version is newer than the PostgreSQL client tools in the image. `pg_dump --version` inside the container shows theirs.
- `dump timeout` means the database took longer than `DUMP_TIMEOUT`, so raise it.
- `dump other` with `detail="pg_dump left a process that outlived SIGKILL"`, or `psql` or `pg_restore` in place of `pg_dump`, means a PostgreSQL tool process outlived `SIGKILL`. A process does that only while the kernel holds it, usually on a disk or network mount that stopped answering, so check the storage behind `DUMP_DIR`. The process ends once that storage answers or the host restarts.

## The container is unhealthy

- The image's healthcheck gives a starting container 6 minutes before a failed check counts. With many databases, raise `start_period` under `healthcheck:` in compose. [How it works](how-it-works.md#health) has the details.

## A request is refused

- The log shows `dropping ALLOWED_HOSTS entries` with `positions`. Those entries, counted from 1, are not a bare host name or IP address, so no `Host` can match them. An entry with a scheme, a path, a wildcard, a CIDR range, a space inside the name or only a port is one of them. A space at either end is removed and the name is kept. Write each as a bare name or address, such as `pg-autodump` for `http://pg-autodump:9472`.

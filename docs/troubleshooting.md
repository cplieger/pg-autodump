# Troubleshooting

This page lists the failures pg-autodump reports, with the fix for each, for readers whose dumps fail or whose container shows unhealthy. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) says what the healthcheck proves.

## A dump fails

Each failed dump logs a `dump <result>` line for its database. [How it works](how-it-works.md#results) lists every result.

- `dump auth_error` means the role, its password or the database name is wrong, or `.pgpass` is not mode 0600 and owned by the container user.
- `dump connect_error` means the container cannot reach that host and port. Give it a network that reaches your server.
- `dump version_mismatch` means the server's major version is newer than the PostgreSQL client tools in the image. `pg_dump --version` inside the container shows theirs.
- `dump timeout` means the database took longer than `DUMP_TIMEOUT`, so raise it.

## The container is unhealthy

- `health preconditions not met` naming `DUMP_DIR` means the container user cannot write to `./dumps`. Repeat step 5 of the [quick start](../README.md#quick-start).
- The image's healthcheck gives a starting container 6 minutes before a failed check counts. With many databases, raise `start_period` under `healthcheck:` in compose. [How it works](how-it-works.md#health) has the details.

## A request is refused

- A `POST /dump`, a scrape or a probe gets `403` with `host_not_allowed`, and the log shows `httpserver: host not allowed` with the `host` it sent. Add that name or address to `ALLOWED_HOSTS`.
- The log shows `dropping ALLOWED_HOSTS entries` with `positions`. Those entries, counted from 1, are not a bare host name or IP address, so no `Host` can match them. Examples are an entry with a scheme, a path, a wildcard, a CIDR range, a space or only a port. Write each as a bare name or address, such as `pg-autodump` for `http://pg-autodump:9472`.

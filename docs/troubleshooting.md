# Troubleshooting

This page lists the commonest failures pg-autodump reports, with the fix for each, for readers whose dumps fail or whose container shows unhealthy. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) says what the healthcheck proves.

The README's [Troubleshooting](../README.md#troubleshooting) covers `auth_error`, `connect_error`, an unwritable `DUMP_DIR` and a refused `Host`.

## A dump fails

Each failed dump logs a `dump <result>` line for its database. [How it works](how-it-works.md#results) lists every result.

- `dump version_mismatch` means the server's major version is newer than the PostgreSQL client tools in the image. `pg_dump --version` inside the container shows theirs.
- `dump timeout` means the connection check ran out of its 10 seconds, or the dump and its check ran out of `DUMP_TIMEOUT`. `duration_s` counts from the start of the connection check, and a dump that ran out logs at least `DUMP_TIMEOUT` seconds, so a shorter one is the connection check: the server took the connection and did not finish the login or the check's query in time, so look at the server. When it is the dump, raise `DUMP_TIMEOUT`.
- `dump other` with a `detail` that starts with `psql probe:` names why the connection check failed, such as a TLS setup failure, no free connection slot or a server that is starting up. A `detail` of `psql probe exited` and a number gives the exit status alone. Check the client settings first, such as a `PGSSLMODE` value libpq does not know, which stops `psql` before it connects to PostgreSQL. Then check the server's log if the request reached the server.
- `dump other` with `detail="pg_dump left a process that outlived SIGKILL"`, or `psql` or `pg_restore` in place of `pg_dump`, means that once that PostgreSQL tool exited, another process in its process group, usually one it started, was still there after `SIGKILL`. A process ignores `SIGKILL` only while it is stuck in the kernel, and it ends once the kernel releases it or the host restarts.

## The container is unhealthy

- The image's healthcheck gives a starting container 6 minutes before a failed check counts. With many databases, raise `start_period` under `healthcheck:` in compose. [How it works](how-it-works.md#health) has the details.

## A request is refused

- The log shows `dropping ALLOWED_HOSTS entries` with `positions`. Those entries, counted from 1, are not a bare host name or IP address, so no `Host` can match them. An entry with a scheme, a path, a wildcard, a CIDR range, a space inside the name or only a port is one of them. So is a name with a hyphen at the start or end of a part, such as `web-`, and one whose last part is a number, such as `web.1`. Rename such a service, or call it by its address. A space at either end is removed and the name is kept. Write each as a bare name or address, such as `pg-autodump` for `http://pg-autodump:9472`.

# How it works

This page describes what pg-autodump does during a dump run and what its health means. Read it to judge how pg-autodump fails before you rely on it.

## One dump, step by step

For each database, pg-autodump does four things in order:

1. It checks the connection: it opens a TCP connection to the server, then connects with `psql` as the backup role and runs one query. A check that fails gives that database a [result](#results) such as `connect_error`, `auth_error`, `version_mismatch` or `other`, and that database is not dumped.
2. It runs `pg_dump --format=custom` over the network into a temporary file in that server's folder. The custom format is compressed by `pg_dump` by default, and `pg_restore` reads it.
3. It checks that the file is not empty and that `pg_restore --list` can read its table of contents. A file with zero bytes is `empty`, and one whose header or table of contents `pg_restore --list` refuses to read is `truncated`. A check that fails any other way, such as a `pg_restore` the image can no longer start or one a signal ended, is `other`. [Results](#results) says when a stop or `DUMP_TIMEOUT` turns a failure into `killed` or `timeout`.
4. Only then does it rename the file into place and flush the folder to disk. The previous good dump stays untouched by any failure before this step. A rename that reports an error may still have happened, so a `rename_failed` at this step does not promise that the previous dump is kept.

The check in step 3 checks the archive's header and table of contents and leaves the data itself to a restore, so a restore test of your own is still worth doing now and then.

pg-autodump asks for mode 0600 on dump files, and sets it again after creating each one, and asks for 0700 on the server folders it creates. Where the filesystem keeps that mode, only the container user can open the dumps by mode. It refuses a `DUMP_DIR` or a server folder that is a symbolic link or is not a folder, so a dump never lands anywhere else.

`DUMP_DIR` is your backup folder, so who else can reach it, its server folders and the dumps is your call. pg-autodump uses a server folder it finds as it is, whoever owns it, and removes no access-control entry that new files and folders inherit from yours. Your filesystem may still rewrite those entries, or decline the mode, when the mode is set. pg-autodump reports none of this.

## Results

Every database gets one result per run, from a fixed list:

| Result | Meaning |
| --- | --- |
| `ok` | Dumped, checked and in place |
| `empty`, `truncated` | The new dump has zero bytes, or `pg_restore --list` refused to read its header or table of contents, so the old one stays |
| `timeout` | The connection check or the dump ran out of its limit, 10 seconds or `DUMP_TIMEOUT`, before it ended with a result of its own |
| `killed` | A stop ended the connection check or the dump before it ended with a result of its own |
| `pg_error` | `pg_dump` exited with an error |
| `connect_error` | The connection check could not set up the connection, and the line's `err` says why: the TCP connection failed, or `psql` could not find the host name, connect, or finish connecting before its connect timeout |
| `auth_error` | The backup role could not sign in at the connection check, or the database does not exist. The server can refuse the password `psql` sends (from `PGPASSWORD`, or the line `psql` picks from the password file) or the client certificate, `pg_hba.conf` can reject the connection, the role can lack the `LOGIN` attribute or the `CONNECT` privilege, and `psql` fails the same way when it has no password to send |
| `version_mismatch` | The connection check found a server newer than the image's PostgreSQL client |
| `other` | An environment fault, such as a PostgreSQL tool the image can no longer run, a dump file the filesystem cannot finish writing, or a tool process that outlived `SIGKILL`. A connection check that failed for any other reason is `other` too, such as a TLS setup failure, a server with no free connection slot, or the connection limit of the role or the database |
| `invalid`, `duplicate` | The `DB_SPECS` entry was rejected |
| `mkdir_failed`, `rename_failed` | `DUMP_DIR` or the server folder could not be created, flushed to disk or opened, a folder or special file holds the dump's name, or the final rename failed |
| `skipped` | A stop came before this database's turn |

A successful dump stands even when a stop or a limit ended its connection check or dump. These results stand too:

- `connect_error`, `auth_error` and `version_mismatch`.
- `pg_error`, `empty` and `truncated`.
- `rename_failed` for a folder, symbolic link or special file at the dump's name, or for a failed final rename.
- `other` for a connection check that `psql` failed on its own, or for a process left in a tool's process group after `SIGKILL`.

Any other failure reads `killed` or `timeout` once the check or the dump was stopped or out of time, and its own detail is dropped. A server folder that cannot be set up and a tool that a signal ended are two such failures. So `timeout` says that the limit ran out, not why.

A run fully succeeds only when every result is `ok`.

## Running databases in parallel

`DUMP_CONCURRENCY` databases dump at the same time, 2 by default. pg-autodump also dumps databases of the same server at the same time, because the common setup is one server with many databases. The setting is the only control over the load a run puts on your servers.

## One run at a time

Runs never overlap inside one container. A lock file under `/tmp/pg-autodump` covers both the server and any `pg-autodump run` started inside the same container. The kernel releases the lock when its process ends, so a crashed run never leaves it stuck.

- A timer tick, `POST /api/dumps/run` or `trigger` that finds a run in progress is skipped, and HTTP callers get `429` with the code `dump_in_progress`.
- A `pg-autodump run` that finds a run in progress queues one more run and exits `0`. The running process does that run when its current one ends, so the request is never lost. Further requests during the same run collapse into that one.

Each run starts by deleting temporary files that a crashed run left in the server folders. It removes only files in its own temporary-file format, never a dump.

## Stopping

On a stop signal, the container turns unhealthy, stops accepting HTTP requests and waits up to `SHUTDOWN_TIMEOUT` for the running dump to finish. When that time runs out, it cancels the dump, stops `pg_dump` and removes the unfinished file, which takes up to 11 more seconds. Each `pg_dump` runs in its own process group, so a stop signal sent to the container never reaches a dump directly.

## Health

The healthcheck runs `pg-autodump health`, a request to `/healthz` over loopback, which needs no shell or `curl`. The server keeps the verdict in memory and sets it at the end of every run it does, whether the timer, `POST /api/dumps/run` or `trigger` started it. A `pg-autodump run` started inside the container reports by its exit code and leaves the server's verdict alone. It does write the last-run record, which the server reads at its next start.

- Healthy means the most recent run fully succeeded.
- Unhealthy means a database failed or a run could not start. A run cannot start when a PostgreSQL tool cannot run, `/dumps` is not writable or `DB_SPECS` is empty. It stays unhealthy until a run fully succeeds.
- A run cut short by a stop leaves the previous verdict in place.

The log says why. Look for the per-database `level=ERROR` line or the `level=ERROR` start-check line. After a restart, the `pg-autodump listening` line and a `booting unhealthy` warning name the recorded last run. A caller also sees it as a `500` answer with the code `dump_failed` or a non-zero `run` exit code.

At start, health follows the [last-run record](configuration.md#the-startup-dump-and-the-last-run-record):

- With the built-in timer, the container starts healthy only when the record shows a fully successful run within one interval. Otherwise it is unhealthy while the startup dump runs.
- With `DUMP_INTERVAL=off`, it starts unhealthy when the last recorded run failed, and healthy otherwise. A new deployment has nothing to report until its first trigger.

The image sets a 6-minute start period, one default `DUMP_TIMEOUT` round plus some margin. A healthy check inside that window ends it early, and a container still dumping is reported unhealthy only after it. Size `healthcheck.start_period` in your compose file for the time your first dump takes.

With the built-in timer, health also fails when no run has refreshed a healthy verdict in two intervals plus one run's longest time. That catches a timer that stopped firing. `GET /healthz` applies that age limit, and the Docker healthcheck asks `/healthz`, so the two always agree. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) lists what it answers.

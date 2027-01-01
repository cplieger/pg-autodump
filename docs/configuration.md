# Configuration

This page explains every pg-autodump setting in depth, for readers who want to change more than the quick start sets. The short table is in the README's [configuration reference](../README.md#configuration-reference).

## Where settings live

Settings are environment variables. pg-autodump reads them once at start, so recreate the container after a change.

A malformed or out-of-range value falls back to its default, with two exceptions. A `DUMP_TIMEOUT` from 1 to 9 is raised to 10, and a negative `DUMP_INTERVAL` turns the built-in timer off. Either way the container logs a warning at start that names the variable and the form it wants. The warning never names the value, in case a secret was set in the wrong variable.

Three cases stop the start instead, all described below. One is a `DUMP_DIR` with a `..` part. Another is a `DUMP_KEEP` that is not a whole number from 1 to 9223372036854775807, because falling back to the default would delete dumps you meant to keep. The third is a token that is blank, cannot be read, or is not a token68, from `AUTH_TOKEN_FILE` when it is set and from `AUTH_TOKEN` otherwise.

## Databases to dump

`DB_SPECS` lists the databases as space-separated `host[:port]:database:role` entries. The port defaults to 5432. pg-autodump dumps only the databases listed here, and it does not discover the others on a server.

- A host may use letters, digits, `_`, `-` and `.`. A database name and a role may use letters, digits, `_` and `-`.
- No part may start with `-`, contain `..` or contain a control character.
- An IPv6 host uses the bracketed form, `[2001:db8::1]:5432:myapp:dbdumper_ro`, and the port stays optional. A zone ID or anything else that is not an IP address is rejected inside the brackets.
- A host whose folder name would be longer than 255 bytes is rejected.

An invalid entry is reported as `invalid` under the name `<invalid>/<invalid>`, with its position in the list, such as `entry 2: port: must be an integer in 1..65535`, and skipped. The other databases still dump. A second entry for the same host, port and database is reported as `duplicate`, and the first one is kept. Either result means the run did not fully succeed, so the container turns unhealthy.

## Passwords

libpq reads passwords from the file `PGPASSFILE` names, `/secrets/.pgpass` by default. Each line is `host:port:database:role:password`. The file must have mode 0600, because libpq ignores a password file that other users can read. The container user must own it.

You can set `PGPASSWORD` instead, which libpq uses for every database. A `.pgpass` file is the better choice when the databases use different passwords, because each line is scoped to one host, database and role.

A `.pgpass` line separates its fields with colons, so an IPv6 host needs its colons escaped with backslashes, as in `2001\:db8\:\:1:5432:myapp:dbdumper_ro:password`. Or use `PGPASSWORD` for that host.

The PostgreSQL tools inherit the container's environment, so other libpq variables such as `PGSSLMODE` apply to every connection.

## Scheduling

pg-autodump runs one dump run at a time, and a run dumps every listed database. A run can start in four ways:

- The built-in timer, every `DUMP_INTERVAL`. The default is `24h`, and any Go duration such as `12h` or `90m` works. The shortest interval is one second, so a shorter value dumps once a second.
- `POST /api/dumps/run` on the HTTP port, with the token `AUTH_TOKEN` or `AUTH_TOKEN_FILE` sets.
- `docker exec pg-autodump pg-autodump trigger`, which sends `POST /api/dumps/run` from inside the container with that token itself.
- `pg-autodump run`, the one-shot mode below.

`DUMP_INTERVAL=off`, `disabled` or `0` turns the timer off and leaves scheduling to your own trigger. A negative value also turns it off, with a warning. Pick one scheduling mode per deployment.

### The startup dump and the last-run record

After every finished run, whatever started it, pg-autodump writes a one-line record to `DUMP_DIR/.pg-autodump-last-run`. A run that cannot open `DUMP_DIR` writes none. The built-in timer reads it at start.

- When the latest run on record fully succeeded less than one interval ago, the startup dump is skipped. The first timed dump then comes one interval after that run ended, so a restart neither adds a dump nor delays the next one.
- Otherwise, when that run failed or is older, or there is no record, pg-autodump dumps right away at start.
- Only a run in which every listed database dumped and passed the check counts as a success. After a failed run, every restart dumps again until a run fully succeeds. A failure before the final rename keeps the previous dump.
- A run cut short by a stop records nothing, and the previous record stands. A redeploy during a dump keeps the timer's schedule, and the new container's health follows that previous record. A recent success starts it healthy, and a failed or older record starts it unhealthy while the startup dump runs.
- When `/dumps` is not kept across container recreates, the record is lost and every start dumps once.
- A record the container can read but not rewrite is ignored with a warning. The startup dump then runs, and the container stays unhealthy until it succeeds.

The record is harmless if your backup tool collects it.

### One-shot mode

`pg-autodump run` does a dump run and exits, after any further run that another `run` asked for meanwhile. When a run is already going in the container, it leaves a request instead, as described below. It suits cron, a systemd timer, a Kubernetes CronJob or Ofelia, where the scheduler owns the timing and reads the exit code:

```sh
docker run --rm \
  -e DB_SPECS="mydb-host:5432:myapp:dbdumper_ro" \
  -v ./secrets/.pgpass:/secrets/.pgpass:ro \
  -v ./dumps:/dumps \
  ghcr.io/cplieger/pg-autodump:latest run
```

- The exit code is `0` when every listed database dumped in its own run. It is not `0` when any database failed, or when the PostgreSQL tools cannot run, `/dumps` is not writable or `DB_SPECS` is empty.
- A stop signal during a run stops the `pg_dump` in progress cleanly. That database is reported as `killed`, unless it had already ended `ok` or with a result that stands, such as `rename_failed` for a final rename that returned an error and may still have happened, and the exit code is not `0`. [How it works](how-it-works.md#results) gives the rule. A stop that lands before the run starts logs `shutdown signalled before the run started; nothing dumped` at `WARN` and exits `1`.
- `run` opens no HTTP port and ignores `LISTEN_ADDR`, `DUMP_INTERVAL` and `SHUTDOWN_TIMEOUT`, so it has no `/metrics`. Alert on your scheduler's job result instead. It still checks `AUTH_TOKEN` and `AUTH_TOKEN_FILE` when they are set. One that would stop the server, such as a blank `AUTH_TOKEN_FILE`, makes `run` exit 1 before any backup. The image's healthcheck asks the resident server's `/healthz` and says nothing useful about a container that runs once and exits.
- Runs inside one container never overlap. Separate one-shot containers do not share this lock, so their scheduler must keep them from overlapping. When `run` is started inside a container where a run is already going, it leaves a request for one more run, or finds one already waiting, and exits `0` at once. When it cannot record the request, it exits `1`. The running process normally does that run as soon as the current one ends, and its per-database results are in that process's log, but a stop drops it. This makes a stray manual `run` safe, and it is not meant for running both modes on a schedule.

`trigger` and `run` behave differently on a busy container. `trigger` gets `429` with the code `dump_in_progress` and exits with an error, while `run` leaves its request for the running process and exits `0`, or `1` when it cannot record it.

## Retention and file layout

Each database's dump goes into a folder for its server, named `<host>_<port>`, so two databases with the same name on different servers never share a file:

```text
/dumps/
  db1.example.com_5432/myapp.20261002T020000Z.dump
  db2.example.com_5432/myapp.20261002T020000Z.dump    # same database name, different server
  apphost_5433/myapp.20261002T020000Z.dump            # same host, a second server on port 5433
  @2001-db8--1_5432/myapp.20261002T020000Z.dump       # IPv6 host, colons written as dashes, prefixed with @
  .pg-autodump-last-run
```

With `DUMP_KEEP` above 1, the default 7, each run writes `<database>.<UTC time>.dump`. Once that dump has passed the check and is in place, the run keeps it and the newest `DUMP_KEEP` minus one other dumps of that database in that server's folder, and deletes the rest, so a failed dump deletes nothing. A new dump dated after its run's start, as the second of two runs that start in the same second is, does not count itself, so that run keeps the newest `DUMP_KEEP` other dumps beside it. Each database's run starts when a worker takes it, and its name carries that time. Retention never counts one server's dumps against another's. A failed prune is logged and does not fail the dump.

The time in a new name is the run's start, rounded down to the second, or the next second that no entry in the folder holds, as when two runs start in the same second. A dump dated after the run's start, as after the clock went back, is kept and not counted, so retention keeps the dumps written since by their own count. While one the container user owns is there, each run logs `msg="dump.retention.clock_behind"` at `level=WARN` before it dumps, with `setting=DUMP_DIR`, `server`, `db` and `ahead_s`, how many seconds the latest of them is dated after the run's start second. On a mount that gives every file another user, such as an NFS export with `all_squash`, the warning does not show. Once the real time passes their dates, they count again and age out like the others. A server folder that cannot be listed, or a run whose name would be dated outside the years 0000 to 9999, fails that database's run with `other`; its dumps stay as they are and the other databases still dump.

To remove the dumps dated ahead sooner, stop pg-autodump and every job that runs `pg-autodump run`, check that the clock is right, move those dumps out of the server folder and keep them as backups, then start pg-autodump and those jobs again.

With `DUMP_KEEP=1`, each run overwrites one `<database>.dump`. Choose this when your backup tool keeps the versions. A `DUMP_KEEP` that is not a whole number from 1 to 9223372036854775807, such as `0`, `two`, `30d` or an empty value, stops the start, and `run` exits 1 before any backup. Remove the setting to keep 7.

The names `<database>.dump` and `<database>.<UTC time>.dump`, with the time exactly as pg-autodump writes it, are pg-autodump's. Retention counts and picks for deletion only regular files named `<database>.<UTC time>.dump`, dated at or before the run's start and owned by the user the new dump belongs to, never `<database>.dump`. That user is the container user, or the one user a mount such as an NFS export with `all_squash` gives every file. The newest-dump metrics read regular files with either name. A copy you rename, such as `myapp.before-upgrade.dump`, a symlink, a file another user owns and any other file in a server folder are never picked for deletion, so their retention and permissions are yours to manage. A file you place under one of pg-autodump's names counts as one of its verified dumps. Place or replace files under these names only while pg-autodump and every job that runs it are stopped, because a run deletes whatever holds a name it picked to prune.

Changing `DUMP_KEEP` between `1` and a larger value leaves the other mode's files in place. The timestamped dumps stay when you switch to `1`, and the last `<database>.dump` stays beside the timestamped dumps when you switch back. A new `DUMP_KEEP` above 1 takes effect at each database's next successful dump, which deletes the timestamped dumps beyond it. Check which paths your backup tool reads before you delete the other mode's files.

pg-autodump never reads, moves or deletes other files at the root of `/dumps` or in a server folder, apart from its own leftover temporary files, named `.atomicfile-<digits>.tmp`, which every run tries to remove from the root and from the folders of the servers in `DB_SPECS`. Other folders in `/dumps` are never swept. Keep other programs that write temporary files named like these out of the root and those folders.

## Timeouts and stopping

`DUMP_TIMEOUT` is the number of seconds one database's dump and its check may take, 300 by default, at least 10 and at most 9223372021. The connection check before them has its own limit of 10 seconds, and a successful check starts a fresh `DUMP_TIMEOUT`. A check or a dump whose limit ran out before it ended with a result of its own is reported as `timeout`.

`SHUTDOWN_TIMEOUT` is how long a stop waits for a running dump to finish, as a Go duration such as `315s`. It defaults to `DUMP_TIMEOUT` plus 15 seconds, and a value below `DUMP_TIMEOUT` is used but logs a warning, because a stop may then cancel a dump. When the time runs out, the dump is cancelled, `pg_dump` is stopped and its unfinished file is removed, which takes up to 11 more seconds. Set the compose `stop_grace_period` to at least `SHUTDOWN_TIMEOUT` plus about 15 seconds.

`DUMP_CONCURRENCY` sets how many databases dump at once, 2 by default. Raise it for many servers or fast storage. Set `1` when one slow backup disk holds `/dumps`.

## Dump folder and disk space

`DUMP_DIR` is the folder inside the container, `/dumps` by default. A value with a `..` path part stops the container at start instead of silently writing somewhere else. A name that only contains dots, such as `/dumps/a..b`, is fine. pg-autodump creates the folder when nothing is at that path, at the start-up check or a run. A `DUMP_DIR` that is a symbolic link or is not a folder fails the start-up check, so `pg-autodump run` exits before any dump and the server starts unhealthy. A scheduled or triggered run then fails each database it reaches with `mkdir_failed`, unless that database's server cannot be reached first. Mount the folder itself at that path instead. The folders above it are followed as they are.

`DUMP_FREE_KB_WARN` logs a warning when free space on the dump folder is below that many KB at the start of a run, 1048576 (1 GiB) by default. `0` turns it off. The warning never stops a run.

## HTTP endpoints

The server listens on `LISTEN_ADDR`, `:9472` by default. A request whose `Host` is not listed in `ALLOWED_HOSTS` gets `403` with the code `host_not_allowed` on every route, unless the auth-failure limit below answers first, so a `POST /api/dumps/run` from outside the container, a scrape or a prober must use a listed name. Two kinds of request inside the container need no entry, and they are all an unset list serves:

- one from a loopback address that names a loopback address or `localhost` as its `Host`, such as `127.0.0.1` or `[::1]`, which is how the Docker health check and `pg-autodump trigger` connect;
- one that names the address `LISTEN_ADDR` binds as its `Host`, when that is one address and not loopback, which is how they connect then.

A request inside the container to the compose service name needs that name listed.

List the name your scraper uses, such as the compose service name `pg-autodump` for the target `pg-autodump:9472`. A request through the published port comes from outside the container, even `curl` to `127.0.0.1` on the Docker host, so it needs `127.0.0.1` listed.

An entry no `Host` can match is dropped with a warning naming its position in the list, counting from 1, and the other entries still apply. A list left with none refuses every other `Host` and logs `ALLOWED_HOSTS has no usable entry`.

A request gets `400` with the code `non_canonical_path` and runs nothing when its path has a repeated slash, a `.` or `..` segment (written or percent-encoded), a percent-encoded `/` or `\` inside a segment, or a byte such as `{`, `|` or `^` sent without percent-encoding. Examples are `/api//dumps/run`, `/./healthz`, `/metrics/../healthz`, `/%2e%2e/healthz`, `/api/dumps%2Frun` and `/healthz|`. A single trailing slash, such as `/healthz/`, and any other path that is not one of the routes below get `404` with the code `not_found`, including `/dump`, which earlier releases served. So do `/healthz`, `/readyz` and `/metrics` when asked with a method other than `GET` or `HEAD`. A refused `Host` gets the `403` before this check, and a client the auth-failure limit holds back gets its `429` before either.

- `POST /api/dumps/run` runs every dump and answers `200` when every database dumped, with one entry per database in `DB_SPECS` order: `{"databases":[{"host":"mydb-host","database":"myapp","outcome":"ok","detail":"ok (4823104 bytes)","port":5432,"bytes":4823104}]}`. `outcome` is one of the results [How it works](how-it-works.md#results) lists. `detail` is a line for you to read.
- The run does not use the request body, so any body or none starts the same run. A caller that disconnects does not stop the run.
- Every other answer is a JSON body, `{"code":…,"message":…,"remediation":…,"request_id":…}`, whose `remediation` says what to do:

  | Status | `code` | Meaning |
  | --- | --- | --- |
  | `500` | `dump_failed` | The run ended and at least one database failed. `detail` holds `databases`, the number of databases in the run, `failed`, the number that failed, and `failures`, the first 20 failed databases at most, each with `host`, `database` and `outcome`. The log has a `dump <outcome>` line for every database. |
  | `429` | `dump_in_progress` | A run is already in progress. It carries `Retry-After: 60`, and `retry_after_ms` in the body is `60000`. |
  | `503` | `shutting_down` | The container is stopping, so no run started. |
  | `500` | `no_databases_configured` | `DB_SPECS` names no database. The run still counts as failed, so the container turns unhealthy. |
  | `500` | `cycle_coordination_failed` | The run lock could not be taken. The log line `cycle coordination failed` says why. |
  | `401` | `unauthorized` | The request had no valid `Authorization: Bearer <token>` header, or no token is configured, through `AUTH_TOKEN` or `AUTH_TOKEN_FILE`, so every request that reaches the token check gets it. It also carries `WWW-Authenticate: Bearer`. |
  | `429` | `too_many_auth_failures` | The client sent 10 bad tokens within a minute. Until its oldest one is a minute old, pg-autodump answers every token from the same address like this, the right one too. Other addresses are not held back. Requests with no token, and every request while none is configured, get this answer after 10 at once, or more than one every 6 seconds after that, and hold back no valid token. The answer carries a `Retry-After` header, and nothing ran. |
  | `429` | `rate_limited` | The token sent more than 10 requests at once, or more than one every 6 seconds after that. It carries a `Retry-After` header, and nothing ran. |
  | `405` | `method_not_allowed` | The request was not a `POST`. It carries `Allow: POST`. |

- `trigger` prints each database's `host/database: detail` line to standard output, such as `mydb-host/myapp: ok (4823104 bytes)`, and exits `0` after a `200` that lists the databases. For `dump_failed` it prints a `host/database: outcome` line for each listed failure, and a count of the failed databases the answer did not list. For every refusal it prints one line to standard error with the message, the code, the status and the remediation, such as `trigger: dump already in progress (dump_in_progress, status 429). Wait for the running dump to finish, then send the request again.`, and exits `1`.
- `GET /api/openapi.json` serves the API's OpenAPI document, `GET /api/version` the version of the API, `GET /api/reference` its reference page, and `GET /.well-known/api-catalog` its RFC 9727 catalog, which links the two. They need no token, and they hold no database name, host or setting value. [API reference](api-reference.md) is the same reference in Markdown.
- Every answer pg-autodump writes under `/api` or at `/.well-known/api-catalog`, refusals included, carries the API's `Wire-Version` header. Its answers on the other routes carry none.
- `GET /metrics` serves Prometheus metrics and needs no token. [Monitoring and alerts](monitoring.md#metrics) lists the series.
- `GET /healthz` needs no token and answers `200` with `{"status":"ok"}`, or `503` with `{"status":"unhealthy","reasons":[...]}`. The Docker healthcheck asks this endpoint. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) says what healthy means and when Docker reports the container unhealthy.
- `GET /readyz` needs no token and answers `200` while every database server a valid `DB_SPECS` entry names accepts a connection, or `503`, with no body. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) says what ready means.

`POST /api/dumps/run` needs the token `AUTH_TOKEN` sets. `AUTH_TOKEN_FILE` names a file holding the token instead, such as a Docker secret, and wins over `AUTH_TOKEN`. One trailing line ending is removed from the token it reads. An `AUTH_TOKEN_FILE` that is set but empty or only spaces stops the start, so a compose line pointing at an unset path never starts the server with the HTTP trigger off.

The token must be a token68, the form a bearer token takes: one or more of the letters `A-Z` and `a-z`, the digits `0-9` and `- . _ ~ + /`, optionally followed by `=` signs. `openssl rand -hex 32` makes one. Any other token stops the start, because the server would refuse every request carrying it. The error names the setting the token came from, `AUTH_TOKEN` or `AUTH_TOKEN_FILE`, never the token. To check the file `AUTH_TOKEN_FILE` names, which may end in one line ending, run `{ cat "$AUTH_TOKEN_FILE"; printf '!\n'; } | LC_ALL=C awk 'NR==1{a=$0} NR==2{b=$0} END{exit !((NR==1 && a ~ /^[A-Za-z0-9._~+\/-]+=*!$/) || (NR==2 && b=="!" && a ~ /^[A-Za-z0-9._~+\/-]+=*\r?$/))}' && echo fits`.

With `AUTH_TOKEN_FILE` and `AUTH_TOKEN` both unset, the HTTP trigger is off: every `POST /api/dumps/run`, `pg-autodump trigger` included, is refused, with `401` and the code `unauthorized` once it reaches the token check. The built-in timer and `pg-autodump run` still dump. The server logs a warning at every start that says so. With `AUTH_TOKEN_FILE` unset, a blank `AUTH_TOKEN` stops the start instead, and the error says to unset it to keep the trigger off. Blank means empty or made only of characters Unicode marks as white space or default-ignorable, such as spaces or a zero-width space.

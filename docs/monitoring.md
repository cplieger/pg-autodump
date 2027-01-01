# Monitoring and alerts

pg-autodump serves a metrics page and ships metric alert rules, so a Prometheus-compatible stack learns when a dump fails, when a database's newest dump gets old and when pg-autodump stops answering. If you run Loki and no metric store, a log rule file gives you the failure alert and an alert for runs that stopped. This page lists what each setup gets, the metrics, the log lines, the rules and what the healthcheck proves. [The Grafana dashboard](dashboard.md) has its own page.

## What you get

| You run | You get | You set up |
| --- | --- | --- |
| Prometheus, Mimir or VictoriaMetrics, with Alertmanager (the monitoring guide's starting stack adds Loki) | `PgAutodumpDumpFailed`, `PgAutodumpDumpStale` and `PgAutodumpDown`, and the [dashboard](dashboard.md) of every database's dumps and the free space | A scrape of `/metrics` as job `pg-autodump`, and [`alerts/promql.yaml`](../alerts/promql.yaml) in your ruler |
| Loki and Alertmanager, no metric store | `PgAutodumpDumpFailed` for the container and `PgAutodumpCycleMissing` | [`alerts/logql.yaml`](../alerts/logql.yaml) in Loki's ruler, and a log collector that keeps INFO lines |
| Grafana-managed alerting only | The same rules, imported into Grafana | A Prometheus or Loki data source, and the rules of one file |
| Docker or Unraid only | Docker health, which turns unhealthy while the last run failed or the timer stopped | An uptime prober on `/healthz`, or something that watches Docker health |

## Metrics

The resident server always serves `GET /metrics` on `LISTEN_ADDR`, `:9472` by default, with no token, even when `AUTH_TOKEN` is set. The labels carry your database names and a folder name built from each host and port, so publish the port only to your own network. The `server` label is the per-server folder name under `/dumps`, such as `mydb-host_5432`, and `db` is the database name. Every malformed `DB_SPECS` entry has `server` and `db` both `<invalid>`, so none of its text reaches the page.

| Series | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `pg_autodump_dumps_total` | counter | `server`, `db`, `result` | Dumps by database and [result](how-it-works.md#results), such as `ok` or `auth_error`. Dumps of a run that a stop cut short count too |
| `pg_autodump_dump_ok` | gauge | `server`, `db` | `1` unless the database's latest dump failed. After a restart, a failed run on record sets every database to `0` until the next run |
| `pg_autodump_dump_bytes` | gauge | `server`, `db` | Size in bytes of the newest verified dump file, read at each scrape from the [file names pg-autodump writes](configuration.md#retention-and-file-layout). A file dated after the scrape ranks below every file dated at or before it, so a time written while the clock ran ahead cannot hide later dumps; when every file is dated ahead, the newest of them counts. On storage whose clock runs a few seconds ahead of pg-autodump's, a new dump ranks that way for those seconds, so an older dump dated at or before the scrape can count until then. No sample until the database's first dump |
| `pg_autodump_dump_duration_seconds` | gauge | `server`, `db` | How long the database's attempt in the latest run that finished took, its `duration_s`. No sample after a start until the database's next attempt |
| `pg_autodump_newest_dump_timestamp_seconds` | gauge | `server`, `db` | Modification time of the dump `pg_autodump_dump_bytes` reads. No sample until the database's first dump |
| `pg_autodump_dump_dir_free_bytes` | gauge | none | Bytes free to the container user on the filesystem that holds `DUMP_DIR`, read at each scrape |
| `pg_autodump_last_cycle_timestamp_seconds` | gauge | none | Unix time the latest run ended. After a restart it reads the last-run record |
| `pg_autodump_last_cycle_ok` | gauge | none | `1` when every database dumped and verified in the latest run, else `0` |
| `pg_autodump_cycle_deadline_timestamp_seconds` | gauge | none | Unix time by which the next fully successful run is due, explained below the table. `0` with `DUMP_INTERVAL=off` |
| `pg_autodump_build_info` | gauge | `version` | Always `1`. `version` is the image's release tag |

The cycle deadline is the end of the latest fully successful run, or the time pg-autodump read the last-run record at start when that record shows none or is dated later, plus two `DUMP_INTERVAL` runs and the longest time one run may take. Only a fully successful run moves it, so a failed run leaves it where it was.

Every database in `DB_SPECS` has its labelled series from the start. The counters start at `0`, and `pg_autodump_dump_ok` starts from the last-run record. The size and the newest dump time come from the files, so they keep their values across a restart. A database you remove from `DB_SPECS` has no series after the restart that applies the change.

The size, the newest dump time and the free space come from a read of `DUMP_DIR` at each scrape. When one database's folder cannot be read, that database keeps the size and newest dump time of its last read that worked, and the other databases and the free space stay fresh. When `DUMP_DIR` itself is gone or out of reach, so that its free space cannot be read, all of them keep their last values.

A kept newest dump time still ages, so `PgAutodumpDumpStale` still fires for a database whose folder stays unreadable. A value with no read that worked since the start is absent from the page.

The page also carries the Go runtime and process families (`go_*`, `process_*`) under the names Go's official Prometheus client uses, so stock Go dashboards work. The bundled [dashboard](dashboard.md) shows the `pg_autodump_*` series in Grafana.

A scrape config for the default port:

```yaml
scrape_configs:
  - job_name: pg-autodump
    static_configs:
      - targets: ["pg-autodump:9472"]
```

Keep the job name `pg-autodump`, because `PgAutodumpDown` reads it. List the target's name, `pg-autodump` here, in `ALLOWED_HOSTS`, or every scrape gets `403` with `host_not_allowed`. An IP address and `localhost` need no entry. A scraper on another host needs the port published to that network.

The metrics come from the resident server. A one-shot container whose command is `run` serves no `/metrics`, so in that setup load `alerts/logql.yaml` or alert on your scheduler's job result instead. A `run` started with `docker exec` writes the dump files and the last-run record but not the server's metrics or health. With `DUMP_INTERVAL=off`, `PgAutodumpDumpStale` notices its failures after 50 hours and `PgAutodumpDumpFailed` does not.

## Logs

pg-autodump writes structured `key=value` logs to standard error, with UTC timestamps, at `INFO` and above.

- One result line per database the run attempted. A successful dump logs `msg="dump ok"` at `level=INFO`, a stopped one `msg="dump killed"` at `level=WARN`, and any other failure `msg="dump <result>"` at `level=ERROR`, for example `msg="dump auth_error"`. Each line carries `host`, `db`, `reason`, `bytes` and `duration_s`, plus `detail` on a failure. `duration_s` runs from the start of the connection check until the result is decided, without the cleanup after it (removing a failed dump's temporary file, pruning old dumps). [How it works](how-it-works.md#results) lists every result.
- A `connect_error`, `auth_error` or `version_mismatch` line has `detail` set to its result. Its `err` names the cause, such as a refused password or a missing database. A `pg_error` line, and an `other` line from the connection check, name in `detail` the error pg-autodump recognized, such as a refused `PGOPTIONS` value or a TLS setup failure. pg-autodump reads only the last failure the tool reported in the first 64 KiB of its output, so when a host name has several addresses, the address tried last decides. When pg-autodump does not recognize that failure, `detail` gives the exit status alone, such as `dump failed: pg_dump exited 1` or `psql probe exited 2`. Check the client settings first, then the server's log if the request reached the server. Neither field copies the tools' text, because libpq and the server repeat the password file path and option values in it.
- A `killed` dump was cancelled by a stop, which is an expected operator action, not a dump failure. A `killed` or `timeout` line carries `detail` set to its result and no `err`. An `invalid` or `duplicate` entry and a database a stop reached before its turn (`skipped`) get no line of their own; the run's counts and the metrics hold them.
- Before each run, pg-autodump removes stale temporary files from `DUMP_DIR` and its server folders and logs once when it is done. `msg="reclaimed stale temp files"` at `level=INFO` carries the `count` removed. `msg="stale temp cleanup failed"` at `level=WARN`, with `server` when it is a server folder and a `reason`, names a folder it could not open or read, and `msg="stale temp files could not be reclaimed; orphans are accumulating under the dump dir"` at `level=WARN` carries the `unreclaimed` count. A stop during the sweep drops both warnings, and the `count` line still logs when it removed any.
- One `msg="dump cycle complete"` line at `level=INFO` at the end of every run that finishes, whatever started it, with `total`, `ok` and `failed` counts. This is the only line the log rules read.
- A run that a stop cuts short logs `msg="dump cycle cut short"` at `level=WARN` instead, with the same counts. It keeps the previous verdict and writes no `dump cycle complete` line, so it changes no alert in either file.
- At start, a `msg="pg-autodump listening"` line with the number of databases, the interval and whether the container started healthy.
- During start-up the server handles a stop signal as a shutdown: one `msg="shutting down"` line at `level=INFO` and exit code `0`, never a refusal line. A filesystem call already blocked on a stalled `DUMP_DIR` can delay it, and a start-up fault the stop hid is reported at the next start if it is still there.
- When a scrape cannot read the free space of `DUMP_DIR`, one `msg="measure.collector.read_failed"` line logs at `level=WARN` with `error_type`. Its value is `not_exist` when the folder is gone, `permission` when it is out of reach, and `other` for any other failure. A failure that stands logs the line again each time its `error_type` changes. Once a read works, one `msg="measure.collector.read_recovered"` line at `level=INFO` with `duration`, how long the failure stood.
- When a scrape cannot read one database's folder under `DUMP_DIR`, one `msg="cannot read a database's dump folder"` line logs at `level=WARN`. It carries `setting=DUMP_DIR`, `server`, `db` and a `reason` such as `permission denied`. Once a read of that folder works, one `msg="database dump folder readable again"` line logs at `level=INFO` with `setting`, `server` and `db`.
- `msg="cycle.lock_folder.reach_wide"` logs at `level=WARN` at start, with `reach`, such as `directory reachable by group bits`, when users besides the container user can reach the run lock's folder, or its reach cannot be shown.

When `PgAutodumpDumpFailed` fires, the `reason` of the database's line, or the `result` label in the metrics, names the cause:

- `connect_error`, `auth_error` and `pg_error` point to a wrong setting or a database that is down.
- `timeout` means the connection check ran out of its 10 seconds, or the dump and its check ran out of `DUMP_TIMEOUT`, which starts when the connection check passes, before either ended with a result of its own. `duration_s` counts from the start of the connection check, so a dump that ran out of `DUMP_TIMEOUT` logs at least that many seconds.
- `empty` means the dump file has zero bytes. `truncated` means `pg_restore --list` refused to read the dump's header or table of contents.
- `mkdir_failed` means `DUMP_DIR` or a server folder could not be created, flushed to disk or opened. `rename_failed` means a folder or special file holds the dump's name, or the final rename failed, for example on full, read-only or failing storage. A `rename_failed` whose `detail` ends with `unless the rename took effect` may still have replaced the previous dump, so look in the folder.
- `other` means an environment fault, such as a PostgreSQL tool the image can no longer run or a dump file the filesystem cannot finish writing. It also means a connection check whose `psql` exited with another failure. Examples are a TLS setup failure, no free connection slot, and the connection limit of the role or the database. A `detail` of `<tool> left a process that outlived SIGKILL` names a leftover process. Once the `psql`, `pg_dump` or `pg_restore` process exited, another process in its process group was still there after `SIGKILL`.

## Alerting

The rules ship as files in [`alerts/`](../alerts/). Load `alerts/promql.yaml` or `alerts/logql.yaml`, not both. They hold the same failure alert under the same name, and both would fire for one fault.

- [`alerts/promql.yaml`](../alerts/promql.yaml) is for Prometheus, Mimir, vmalert or another ruler that reads Prometheus rules. It reads the `pg-autodump` scrape job. [`alerts/promql_test.yaml`](../alerts/promql_test.yaml) holds its `promtool test rules` fixtures.
- [`alerts/logql.yaml`](../alerts/logql.yaml) is for Loki's ruler. It reads the `dump cycle complete` line, which is written at `level=INFO`, so if your log collector filters by level, keep INFO lines. Save it in Loki's rules folder, as [Loading an app's alert rules](https://github.com/cplieger/docs/blob/main/docs/monitoring.md#loading-an-apps-alert-rules) shows.

`PgAutodumpDumpStale` and `PgAutodumpDown` exist only in `alerts/promql.yaml`, and `PgAutodumpCycleMissing` only in `alerts/logql.yaml`. Each file covers a stopped app and a stopped timer under its own names.

| Alert | Fires when | Severity |
| --- | --- | --- |
| `PgAutodumpDumpFailed` | A database's latest dump failed. It holds until a run dumps that database (`promql.yaml`, per database) or until a run has no failure (`logql.yaml`). | critical |
| `PgAutodumpDumpStale` | No run fully succeeded by the cycle deadline plus 15 minutes, or with `DUMP_INTERVAL=off` a database's newest dump is over 50 hours old (`promql.yaml` only). | warning |
| `PgAutodumpDown` | No scrape of pg-autodump has succeeded for 5 minutes (`promql.yaml` only). | warning |
| `PgAutodumpCycleMissing` | No `dump cycle complete` line arrived in 50 hours (`logql.yaml` only). | warning |

`PgAutodumpDumpStale` has two arms, and `pg_autodump_cycle_deadline_timestamp_seconds` picks one. While the built-in timer runs, the deadline is above `0` and the alert fires 15 minutes after it passes, which covers a stopped timer and runs that keep failing. The app works the deadline out from `DUMP_INTERVAL`, `DUMP_TIMEOUT`, `DUMP_CONCURRENCY` and the number of databases, so this arm has no window to change.

With `DUMP_INTERVAL=off` the deadline reads `0`, and the alert fires per database when its newest verified dump is older than 50 hours. A database with no dump yet has no newest-dump series, so a new install stays quiet until its first dump. Load the rule file of the release you run, since an older image serves no deadline and neither arm can fire.

Thresholds and the `severity` labels are starting points. The 50-hour windows are two runs of the default 24-hour `DUMP_INTERVAL` plus time for the run, so one late run does not page. If you trigger dumps on another cadence with `DUMP_INTERVAL=off`, set the window in `alerts/promql.yaml` to two of your runs plus the time a run takes. Set the window in `alerts/logql.yaml` the same way whenever your runs are more than 24 hours apart. In `alerts/logql.yaml`, change the `container` selector to the label your log collector sets, and keep the scrape job name `PgAutodumpDown` reads.

The log rules read the container's own log stream. That stream covers the resident server, where the timer, `POST /api/dumps/run` and `trigger` all dump, and a one-shot container whose command is `run`. A `run` started with `docker exec` logs to that exec session instead, so in that setup alert on your scheduler's job result.

## Knowing the app is alive

| Route | Method | Port | Login | Answers |
| --- | --- | --- | --- | --- |
| `/healthz` | `GET`, `HEAD` | `LISTEN_ADDR`, `:9472` by default | none | `200 {"status":"ok"}`, or `503 {"status":"unhealthy","reasons":[...]}` |
| `/readyz` | `GET`, `HEAD` | the same port | none | `200` while every database server a valid `DB_SPECS` entry names answers, or `503`, with no body |
| `/metrics` | `GET`, `HEAD` | the same port | none, so keep the port on your network | Prometheus text format |

**What healthy means.** The server answers, and in the most recent run every database dumped and passed the check. With the built-in timer, that run must also have finished within two intervals plus the longest time one run may take, 48 hours by default plus that time. Past that, the timer has stopped.

With the built-in timer, pg-autodump is unhealthy while the first run after a start is still going, unless the last-run record shows a fully successful run within one interval. With `DUMP_INTERVAL=off`, a new container starts unhealthy when the last recorded run failed, and healthy otherwise. It is unhealthy while it shuts down.

A `503` answer carries one of two fixed sentences. One says no fully successful run is on record, which covers a failed run, a first run still going and a shutdown, because the endpoint cannot tell those apart. The other says the built-in timer has stopped. A database server that is down fails its dump, so it makes the container unhealthy until a run succeeds. That failed run is the fault this app reports.

**What ready means.** Every PostgreSQL server a valid `DB_SPECS` entry names accepts a TCP connection within 2 seconds, so a dump started now can reach each of those databases. `/readyz` answers `503` when one does not, when `DB_SPECS` has no valid entry, and from the moment the container starts to stop. An invalid entry is not dialled, and it still fails the dump, which `/healthz` reports. One check answers every request for 5 seconds, so a prober cannot make pg-autodump open more connections than that.

`/readyz` never follows a run's result, which is what `/healthz` reports. It does not log in, so a wrong password still shows ready and fails the next dump.

The verdict covers the runs the server does, whether the timer, `POST /api/dumps/run` or `trigger` started them. A `pg-autodump run` started with `docker exec` reports by its exit code alone and leaves the server's health as it was. The server reads that run's result from the last-run record at its next start.

**Docker health.** The image checks itself every 30 seconds with `pg-autodump health`, which asks `/healthz` on the container's loopback, or on the address `LISTEN_ADDR` names. Docker marks the container unhealthy after 3 failures, and allows 6 minutes after a start. Docker's health status notifies nobody on its own, and Docker does not restart an unhealthy container. A one-shot container whose command is `run` opens no port, so its exit code is its verdict.

**Who is told.**

| You run | A dead app | A failed run or a stopped timer |
| --- | --- | --- |
| Prometheus with this app's rules | `PgAutodumpDown` | `PgAutodumpDumpFailed`, then `PgAutodumpDumpStale` |
| Loki only | `PgAutodumpCycleMissing` | `PgAutodumpDumpFailed`, or `PgAutodumpCycleMissing` |
| Docker or Unraid only | An uptime prober on `/healthz`, or something that watches Docker health | The same |

If separate monitoring already alerts when this scheduled job produces no result, `PgAutodumpCycleMissing` and `PgAutodumpDumpStale` repeat that coverage. Keep whichever signal you trust more.

**Probing from outside.** Check `GET http://<host>:9472/healthz` and pass on status 200 only, without matching the body. When `<host>` is a name other than `localhost`, list it in `ALLOWED_HOSTS`. Use a 5-second timeout, check every 60 seconds, alert after 3 failures, and wait 6 minutes after a first start, or the time your first dump takes. With `DUMP_INTERVAL=off` a new container reports healthy before its first trigger, because it has nothing to report yet.

In Kubernetes, point the readiness probe at `GET /readyz` with a 5-second timeout. The kubelet calls the pod by its IP address, which needs no entry in `ALLOWED_HOSTS`. Keep the liveness probe a `tcpSocket` probe on the port, because a restart does not clear a failed run.

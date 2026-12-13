# The Grafana dashboard

This page describes each row of pg-autodump's Grafana dashboard and how to keep it matched to your image, for operators who use Grafana with Prometheus.

[`grafana-dashboard.json`](../grafana-dashboard.json) imports as the PG Autodump dashboard. It reads the [metrics pg-autodump serves](monitoring.md#metrics) from a Prometheus data source and needs Grafana 13.2 or newer. When you run more than one container, the pg-autodump variable picks the instance to show. It has one page of three rows:

- Needs attention appears only while `PgAutodumpDumpFailed`, `PgAutodumpDumpStale` or `PgAutodumpDown` fires, with one tile per rule. Each tile reads its rule's `ALERTS` series, which Prometheus and the Mimir ruler store beside your metrics. So the row stays hidden while those rules are not loaded.
- Latest run shows whether the latest run succeeded and when it ended. Its Databases table has one row per database, with these columns:
  - Latest dump, whether the latest dump succeeded. After a start it reads `-` until the database has a dump or a failed run.
  - Newest dump age, which turns yellow at 48 hours, twice the default `DUMP_INTERVAL`.
  - Size, the size of the newest dump, which reads `-` until the database's first dump.
  - Duration, how long the latest attempt took. It looks back over the selected range or 30 days, whichever is longer. So the column still shows the latest attempt after a short range or a restart. It reads `-` when no attempt ran in that time.
  - Failed in the selected range, how many dumps failed in that range, leaving out `killed` and `skipped`, the results of a stop.
- Space and trend charts the free space for dumps, with its latest value in the legend. Beside it, Dump size per database draws one bar per dump cycle, stacked by database. Each bar's height is the space that cycle's dumps take.

## Updating the dashboard

The dashboard is versioned with the image, and the `grafana-dashboard.json` of release `<tag>` matches the metrics that image serves. Each release attaches it with its checksum at `https://github.com/cplieger/pg-autodump/releases/download/<tag>/grafana-dashboard.json`. Each image publish pushes it as the OCI artifact `ghcr.io/cplieger/pg-autodump/dashboard:<tag>`. The file sets `metadata.name` to `pg-autodump`, which Grafana uses as the dashboard UID. Importing a newer copy over the old one updates it in place.

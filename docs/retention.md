# Retention

What shadowlane keeps, for how long, and how it goes away.

| What | Kept for | Setting |
|---|---|---|
| Sanitized request and stable answer (`trace_payloads`) | 7 days from capture | `capture.retention.payloads` |
| Candidate answers and judge detail derived from a payload | as long as the payload | the same |
| Trace metadata, runs, outcomes, counter snapshots: no text | 30 days | `capture.retention.aggregates` |

## How a payload expires

A payload cannot be read from the moment it expires. Every query that returns payload text checks the expiry time, the worker will not start a member whose payload has expired, and a replay plan leaves such traces out.

Removal from disk is by partition. `trace_payloads` is partitioned by the UTC day a payload expires on. When that day is over, every row in its partition has expired, and the cleanup job drops the table. There is no `DELETE` of payload rows and nothing for vacuum to reclaim.

The cost is lateness: a payload stays on disk until the end of the UTC day it expires on, plus the time to the next cleanup run. With the chart's hourly job that is at most 25 hours after expiry. Until then it is unreadable through shadowlane and readable by anyone who can query the table.

## The cleanup job

`shadowlane purge --expired`, hourly in the chart (`cleanup.schedule`), as the user that owns the schema:

1. reapplies every recorded purge: for each trace in `purges` it does again what [`purge --trace`](#removing-one-trace) did. It runs first, so a later step that fails on its lock leaves no restored text in place, and a restored pending member ends as `purged` and not as `payload_expired` in step 6;
2. removes candidate answers and judge detail whose payload has expired;
3. drops the payload partitions whose day is over, and creates partitions up to the retention plus two days ahead;
4. deletes expired rows from the default partition (see below);
5. deletes trace metadata, runs and snapshots past the aggregate retention;
6. marks work that can no longer run.

Dropping or creating a partition needs a lock that conflicts with captures or with queries on the payload table. The job waits at most 5 seconds for it and otherwise fails, and the next run tries again. A capture that waits for the lock is not on the request path: the client already has its answer.

## When a partition is missing

A payload whose expiry day has no partition goes to the default partition, `trace_payloads_default`. Nothing is lost and nothing fails. Rows there are deleted one by one when they expire, as every payload was before partitioning.

A day stays without a partition for as long as the default partition holds a row for it, because PostgreSQL will not create a partition that overlaps rows in the default. This happens when:

- the cleanup job did not run for longer than the horizon (two weeks after a migration, the retention plus two days after a cleanup run);
- `capture.retention.payloads` was raised, until the next cleanup run.

It ends by itself when that day's rows have expired and been deleted.

## Removing one trace

`shadowlane purge --trace <id>` deletes the payload, the candidate answers and the member detail of one trace at once. A pending member of the trace ends as `not_run`/`purged` and its work is deleted, unless a worker holds the lease or is writing to the member at that moment. That member is left to the worker. If the worker does not finish it, the next sweep ends it as `not_run`/`payload_expired`. Text that the worker stores for it after the purge is removed by the next cleanup run. If the sweep ends the same member at the same moment, the purge and the sweep both finish, and the member keeps the reason of whichever reached its work first. A pending member with a candidate or judge call that was sent and never settled ends as `unresolved`/`unknown_dispatch` instead, as it does without a purge: the call may have been billed, so it is closed as `unknown` and its reserved cost stays in the run's total. The purge is recorded in `purges`, and every cleanup run does all of this again for every recorded trace. Outcomes, costs and the counts of outcomes stay. The stored verdict of each judge call stays too. It holds the winner, the reason codes and which position won, and no text, so the report's counts do not change. A report that was already exported still contains what it contained.

## Restoring from a backup

The purge records are in the database that is restored. A backup taken before a purge does not hold that purge's record: the restore removes the record and brings back the trace's text. To keep every purge:

1. Before the restore, save the purge records of the database that is being replaced:
   `pg_dump --data-only --table=purges --inserts --on-conflict-do-nothing "$SHADOWLANE_DATABASE_URL" > purges.sql`
2. Restore the backup. Do not start the proxy or the workers yet.
3. Load the saved records: `psql "$SHADOWLANE_DATABASE_URL" -v ON_ERROR_STOP=1 -f purges.sql`. The backup already holds the records of purges made before it, and `--on-conflict-do-nothing` skips them. A dump without `--inserts` loads with `COPY`, which fails on the first of them and loads none. Use the `psql` that came with the `pg_dump` that wrote the file.
4. Run `shadowlane purge --expired`, then start the proxy and the workers.

A purge made after the last saved copy of `purges` is lost with a restore: its trace comes back with its text and stays. Until the cleanup in step 4 has run, the restored text of every purged trace is in the database.

## Upgrading from a schema without partitions

Migration 3 copies `trace_payloads` into the partitioned table and drops the old one, in one transaction, under an exclusive lock. Captures wait or are dropped (and counted) while it runs, and the proxy keeps forwarding. Take a backup first, and expect the copy to take time in proportion to the table's size.

Rows that expire within two weeks of the migration land in day partitions. Later ones go to the default partition.

## What was checked

- [`partitions_test.go`](../internal/e2e/partitions_test.go): a payload lands in its day's partition; an expired day's partition is dropped with its payload and the derived candidate text; rows with no day partition go to the default partition and are deleted when expired; a day held by the default partition is skipped without an error; a second pass does nothing; a purge of one trace reaches into its partition.
- The same file migrates a version-2 database that holds payloads and checks that each one is kept and where it lands.
- `EXPLAIN ANALYZE` on PostgreSQL 17 with 20,000 payloads over 7 days: looking up one trace's payload scans 2 partitions out of 16, where the same query without the expiry condition in the join scans all 7 that hold rows.
- [`restore_test.go`](../internal/e2e/restore_test.go): a judged trace of a scored run and a pending trace of another run are purged, their rows from before the purge are put back while the purge records stay, and the cleanup job removes the payload, the candidate answer and the member detail again and ends the pending member as `not_run`/`purged` with no work left. Counts, outcomes and judge verdicts of finished members do not change, a judged trace that was not purged keeps its text, and a second pass writes no row. A second test purges a trace whose two judge calls were decisive, and the report's judge block is the same before and after.
- [`store_test.go`](../internal/e2e/store_test.go): a worker sends a candidate call and stops before recording the result. Its trace is purged after the lease ran out, or while the lease is held with the cleanup job running after it ran out. Both times the member ends as `unresolved`/`unknown_dispatch`, the call is closed as `unknown`, and the run keeps the call's reserved cost. A purge and the sweep of a cancelled run end the same member at the same moment, and both finish.

- On the kind demo: a database at version 2 with 200 payloads was upgraded in place by the chart's migration job. All 200 were kept, the proxy captured 40 more through its scoped user, and the cleanup job ran.

Not checked: the migration on a large table, drop and create under sustained capture load, and backups. Backups keep what they contained: give them an expiry no longer than the payload retention.

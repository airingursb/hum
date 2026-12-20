# 16. Reliability and operations

**Repos hosted on hum treat hum as the single source of truth, with no ongoing mirror on another code host. So the first requirement is "never lose a single confirmed write".** How: a merge does one compare-and-swap inside one transaction; PG and object storage are backed up separately; every day the change log is exported and each top-level directory gets a git bundle (a git-format file that holds a repo's whole history) as a cold backup; a restore drill runs every month; background jobs spot-check content hashes daily and recompute hash chains weekly. Once an adopter moves over from another git host and stops keeping the copy there, one layer of safety is gone, and backup drills go from "should" to "must".

Scope for v0.1: `docker compose up` starts humd, PG and SeaweedFS (open-source S3-compatible object storage; the originally planned MinIO community edition was archived in 2026 and no longer ships images), and the health check passes (acceptance list item 1). The merge transaction and idempotency guarantee "no loss under concurrency, a replay takes effect only once" (items 8 and 9). Service targets, backup drills, verify jobs, and monitoring and alerts all come after v0.1.

## 16.1 Service targets

These are starting values set from the design goals; each deployment tunes them to its own load. There is no "mirror lag" metric: hum does not depend on an ongoing mirror, and builds fetch code from hum directly.

| Metric | Target (starting value) | How to measure |
|---|---|---|
| Read API availability | 99.9% per month | Share of non-5xx read API responses, aggregated per minute |
| File read latency | p99 under 300 ms (under 50 ms on cache hit) | Reading one file at a fixed version, from request received to response |
| Merge latency (excluding review) | p99 under 3 s | From merge request received to transaction commit, including three-way merge and retries |
| Event delivery | Oldest undelivered event no older than 5 minutes | Same as the event backlog alert line in 16.6 |
| Loss of confirmed writes | 0 | A merge that returned success and later cannot be found counts as one loss; checked by verify jobs and restore drills |
| Time to restore writes | Within 1 hour | From writes failing (PG primary down, frozen) to writes restored |

(p99 means the latency of the slowest 1% of requests.)

## 16.2 Deployment shape

| Component | Shape | Why |
|---|---|---|
| humd API | Stateless, multiple instances behind a load balancer; only in-memory caches locally (content by hash, directories by version, compiled permission rules) | Losing one is fine; add instances to handle more reads |
| Background jobs | The same binary started in job role. PG leases (PG advisory locks + the `leases` table) ensure only one instance does each kind of work at a time: event delivery split by subscription, export split by target, one each for verify and cleanup | If an instance dies, another takes over once the lease expires; no separate coordination service needed |
| PG | Primary + read replicas. Queries at a fixed version can go to a replica (the data will not change); if the replica has not caught up to that version, fall back to the primary | All metadata lives here; a single database is enough (section 6) |
| Object storage | Anything S3-compatible; split prefixes or buckets by confidentiality level (13.4); server-side encryption; versioning on | File content, read audit details, snapshot bundles, logical backups and cold backup bundles all live here |

- v0.1: one `docker compose` file with three containers (humd, PG, SeaweedFS), see `deploy/` in the repo.
- Production deployment for a team, suggested starting point: at least 3 API instances, 2 background job instances (if one dies the other takes the lease), PG with one primary and one replica.

**Upgrades**: schema migrations use goose (a database migration tool written in Go), add-only (add columns, add tables; renames and column drops ship in two releases, stop using first and then drop). New tables go in new migration files, not 0001 (see D25 in docs/DECISIONS.md). Migrations run before the new version goes live. humd is stateless, so instances are replaced one at a time.

## 16.3 Backup and restore

| What to back up | How | How often | Used for in a restore |
|---|---|---|---|
| PG | The deployer's own PG backups; point-in-time recovery is best | Per the PG config | First choice: restore directly to a point before the incident |
| Logical export of the change log | Export `refs`, `changesets`, `changeset_files`, the three draft tables, approvals, attestations, tags, `git_map`, the keys table (hashes only) and the ops log to files in object storage. The interval tables `path_versions`, `dir_versions` and derived data can be recomputed from the change log and are not exported | Daily | If the PG backup is also broken, rebuild a database from it |
| Object storage | Versioning on, so accidental deletes can be recovered | Continuous | Recover accidentally deleted content |
| Cold backup git bundle | Each top-level directory gets a git bundle in object storage (under the prefix for its confidentiality level). Suggested by another analysis | Daily | If hum is entirely down and PG cannot be restored, plain git can read the full history; also the reference for restore drills |

**Monthly restore drill** (without it, the backups above do not count):

1. Start a new empty PG and build the database from the latest logical export.
2. Recompute the interval table and the directory interval table from the change log.
3. For each top-level directory, recompute the git tree hash of the latest mainline version from the interval table and compare it with the head commit in that day's cold backup bundle. **They must match.** Also run `hum audit verify` to check every line's changeset hash chain and the ops log chain; both must match the anchors outside the database (13.10).
4. Pick a random batch of files, read content by "path + version", and verify hashes.
5. Record how long it took from start until reads and writes worked, and compare with the "restore writes within 1 hour" target.
6. Write the drill result to the ops log. Alert if no drill has run for more than a month.

**Restore order in a real incident**:

```mermaid
flowchart LR
  A["Freeze all lines (refs.frozen, API returns 423)"] --> B["Restore PG (point in time, or rebuild from logical export)"]
  B --> C["Recompute interval tables"]
  C --> D["Run the verify jobs once"]
  D --> E["Check that merges which returned success after the incident are still there (against idempotency records and the ops log)"]
  E --> F["Unfreeze"]
```

Client retries with the same Idempotency-Key take effect as normal after the restore.

## 16.4 Verify jobs

| What to check | How often | What to do on mismatch |
|---|---|---|
| On each git commit export: exported tree hash = tree hash recomputed from the interval table | Every export | Alert on the first occurrence and stop this export target |
| Read back a random 1% of content from object storage and verify sha256 | Daily; a full pass monthly | Alert; recover from versioning or the cold backup bundle |
| Recompute each line's changeset hash chain from the start; ops log chain via `hum audit verify` | Weekly | Alert, compare with anchors outside the database, find who changed the database |
| Interval table consistency: intervals for the same path do not overlap; each live file has exactly one "still valid now" interval; a directory's "entries below" count matches reality | Daily | Alert; recompute that part from the change log |
| Referential integrity: every content hash that appears in the interval table or drafts has a row in `blobs` and an object in object storage (except purged ones and ones pruned by retention) | Daily | Alert; recover or mark |
| Daily anchors: each line's head hash and the ops log chain head written outside the database (13.10) | Daily | Alert if the write fails |

These invariant checks ("every stored piece of content matches its hash" and the like) are written after CarterT27/scion's testing approach. The same code runs in tests and in production jobs (section 17.1).

## 16.5 Failure playbook

| Failure | Impact | Response |
|---|---|---|
| PG primary down | No writes; reads at a fixed version go to replicas and caches | Wait for failover; clients retry with the same Idempotency-Key, drafts are not lost |
| Object storage errors | Uncached content cannot be read, uploads fail | Retry (API returns 503 `UNAVAILABLE`); local caches and instance memory caches cover in the meantime; alert |
| humd instance crashes mid-merge | That merge did not commit | Transaction rolls back, nothing written; the client retries with the same Idempotency-Key and it does not merge twice |
| Background job instance crashes | One kind of work pauses | Another instance takes over once the lease expires and continues from the progress stored in the database |
| Merge logic bug corrupts file content | Wrong content on mainline | The transaction checks the before content (`old_blob`); tree hash comparison on export catches it; revert by changeset; freeze the line if needed |
| Runaway agent writing nonstop | Slows hum down | Rate limit per session (section 9, `RATE_LIMITED`); if it hits the limit several times in an hour, pause the session's writes and notify its owner; revoke its key if needed |
| Event delivery backlog | Builds, indexing and notifications delayed | Alert; subscribers pull by cursor themselves, nothing is lost (15.4) |
| Export to a git remote stuck (e.g. pushing to GitHub) | The remote copy falls behind | Alert; does not affect merges and does not pause them (hum is the source, and builds fetch from hum too) |
| Someone pushes directly to the exported git remote, bypassing hum | Remote and hum diverge | Export carries the "expected old head"; if the push fails, stop this target and alert. A person decides whether to import that commit back into hum (as a draft) or overwrite it |
| Another service on a shared database holds a long transaction | Old versions of the mainline row cannot be cleaned up, merges get slower and slower | See 16.7 |
| Key leak | Someone else can read and write within the key's scope | Revoke (the next request is rejected, and child keys issued from it are void too); look up the ops log by key ID to see what it did; revert related changesets if needed |
| `hum audit verify` reports a broken chain | Someone changed the database directly, or there is a bug | Alert the admin; compare with anchors outside the database to find what was changed; do not freeze automatically (proposal), the admin decides |
| Unusual reads of a restricted directory | Someone may be bulk-fetching restricted content | See the alerts in 13.6; revoke the key |

## 16.6 Monitoring and alerts

hum exports metrics with OpenTelemetry (a common metrics format), and all logs are structured JSON. Deployers hook up their own dashboards and alerts. If an adopter uses another metrics format or alerting system, convert at the adapter layer (section 15.5).

| Metric | Alert condition (starting value) |
|---|---|
| Merge count, file reads, upload volume | Dashboard only; remind to review capacity when week-over-week growth exceeds 50% |
| Merge retry rate (share of compare-and-swaps that lost and retried) | Above 20% for 10 minutes |
| Conflict rate (conflicted merges / all merges) | Above 10% for 1 hour |
| Drafts conflicted for more than 1 day | More than 50 |
| Read p99 | Above 1 s for 5 minutes |
| Export verify mismatch | Alert on the first occurrence |
| Event backlog | More than 1,000 events, or the oldest older than 5 minutes |
| Export lag to git remote (only with an export target configured) | More than 5 minutes |
| Secret scan hit | Notify the submitter and the agent session |
| Unusual reads of a restricted directory | See 13.6 |
| PG: age of the oldest transaction, connections idle in transaction, dead rows and vacuum lag on the mainline table, replica lag | Thresholds open (16.7) |
| Backup jobs, restore drills, daily anchors | Alert on any failure; alert if no drill for more than a month |
| Ops log chain and changeset chain verification | Alert on any failure |

All numbers above are starting values, tuned from real measurements after launch.

## 16.7 PG idle-in-transaction timeout

Flaw no. 4 raised by another agent (partly adopted):

- **The risk is real**: updating a row in PG actually writes a new version and leaves the old one for vacuum. Vacuum can only clean old versions "older than the oldest transaction still running in the database" (replication slots and standby feedback count too). Every hum merge updates the mainline row in `refs`. If another service on the same database holds a long transaction it forgot to commit, old versions of this row can never be cleaned, pile up, and merges get slower and slower. When sharing a database with other services, their problems drag hum down.
- **Not adopted: "start with a single-writer queue"**: at the design-goal load, contention on one row is not a problem at all. A single writer needs leader election across instances, and the complexity is not worth it. Keep it as a scaling tool (batched merges in section 7, section 7.11).
- **To do**:
  1. Set `idle_in_transaction_session_timeout` (disconnect a transaction that stays open without doing work for longer than this) and `statement_timeout` on hum's own account. hum's merge transaction itself takes only 5-20 ms (estimated), so a very short setting is fine.
  2. **Every account on the same database needs an idle-in-transaction timeout**: long transactions from other services block vacuum just the same. When sharing a database, this needs the other side's cooperation.
  3. Monitor the age of the oldest transaction, dead rows in `refs` and vacuum lag, and alert above thresholds (thresholds open).
  4. Give the `refs` table a lower fillfactor so updates happen in place as much as possible and leave less to clean up (proposal, verify under load testing whether it helps).
- Deployment advice: a dedicated PG instance for hum is the safest. If the deployer requires sharing a database with other services, every account on that database needs an idle-in-transaction timeout, and the other side's long transactions must be monitored too.

## 16.8 When to scale

Let metrics decide when to do each step, instead of doing everything up front.

| Signal | What to do |
|---|---|
| Peak file reads above 2,000 per second, or object storage read costs clearly rising | Add a regional cache layer (same API, invisible to users) |
| `path_versions` above 500 million rows | Hash-partition by `path_id` (`changeset_files` partitioned by seq range) |
| Merge retry rate above 30% for a long time | Add batched merges: a background job merges several non-conflicting drafts from the same moment in one transaction, each draft still its own changeset |
| Workspace above 200,000 files, checkout and change scans clearly slower | The client runs a resident process that watches file changes; later consider a virtual file system |
| hum's tables above 200 GB, or its writes clearly slow other services on a shared database | Move to a dedicated PG instance: tables have no foreign keys and no cross-database queries, so moving only changes the connection string |

Reference: openscion (another open-source implementation modeled on Scion) measured about 23-25 durable merges per second on a single line, which shows "one-row compare-and-swap" is enough for the design goal of 10 merges per second.

## 16.9 On-call

- Self-hosted by a person or small team: one person who understands the alerts above and can restore per 16.3 is enough. The runbook lives in the public docs in the hum repo (section 18).
- Production deployment for a team: suggest at least 2 people on rotation; the runbook covers response and rollback steps for every failure in 16.5. The deployer maintains the rotation and runbook.

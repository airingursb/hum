# humverify

The read-only check job of design 16.4, around `internal/store/verify`. The
daily/monthly verify cron and the restore drill (16.3 step 4) run it.

```sh
humverify                                   # daily
humverify -full                             # monthly
humverify -seed 1734 -ratio 0.05 -versions 20
humverify -h                                # every flag
```

Connection settings are the same environment as `humd` (`HUM_PG_DSN`,
`HUM_FS_DIR` or `HUM_S3_*`), each with a flag that overrides it. The JSON
report goes to stdout (or `-out`), the one-line summary to stderr. Flags can be
written `-flag` or `--flag`.

Exit status: `0` every check passed; `1` a check found problems, could not
finish, or blobs were left not hash-checked (see `--allow-skip`); `2` bad usage
or no connection.

## What is checked

| check | default (daily) | `--full` (monthly) |
|---|---|---|
| `content` | `--ratio` (1%) of the live `blobs` rows: object length, sha256, git blob sha1 | every live `blobs` row |
| `audit` | the whole audit chain and every line's changeset chain | same |
| `tree` | `--versions` (5, head included) versions of `--ref` rebuilt from `changeset_files` and compared file by file and directory by directory with `path_versions` / `dir_versions` | same rebuilt versions, **plus** every interval row of the line checked against the change log (each interval starts at a change writing it and ends at a change replacing it; overlaps; bounds), **plus** the retention invariants over every line (see [Retention](#retention)) |

So `--full` means: **all content + the whole-table interval checks**. It does
*not* rebuild more directory trees: that is still `--versions`. The interval
checks already cover every version's files (an interval that disagrees with
the change log anywhere is reported where it starts or ends); what they do not
cover is `dir_versions` child counts at versions that were not rebuilt.

`level_coverage` (confidentiality levels, 13.4) is not in the default list yet:
ask for it with `--checks content,audit,tree,level_coverage` (or alone with
`--checks level_coverage`). See [Levels](#levels).

`--versions -1` rebuilds and compares every version: one read of the
interval tables per version, i.e. versions × live files rows. Fine on a short
line or in a restore drill on a small repo; hours on a long one.

## Compressed blobs and `--allow-skip`

`blobs.compression = 1` (zstd) is reserved and nothing writes it in v0.1.
This build has no zstd decoder (it deliberately pulls in no dependency for
one), so for such a blob only the stored length is checked, not the sha256.
Those blobs are counted as `skipped`, and **a run with skipped blobs fails**:
the summary line starts with how many blobs could not be decoded and were not
hash-checked, and the exit status is 1. Pass `--allow-skip`
(`Options.AllowSkip`) to accept that and pass. When compression lands, the
decoder goes into `checkObject` in `internal/store/verify/content.go` and the
skip goes away.

## Database load and safety

- Every connection is opened with `default_transaction_read_only=on`, so the
  job cannot write even with a role that could, and with a
  `statement_timeout` (`--statement-timeout`, default `10m`, `0` = none).
  `--timeout` bounds the whole run.
- **Prefer a read-only replica** (a hot standby): point `HUM_PG_DSN` /
  `--pg-dsn` at it. The content sample is read in keyset pages of about 10,000
  rows ordered by `(sha256, level)` and the tree check looks blobs up in
  batches, so no single query is large, but `--full` scans `path_versions` and
  `changeset_files` of the line in full.
- The audit check runs core's `VerifyAudit`, which holds **one repeatable-read
  snapshot for its whole run** (every audit row and changeset). On the primary
  that holds back vacuum's horizon for as long as it runs; on a standby with
  `hot_standby_feedback=off` a long run can be cancelled by replication
  conflicts (`canceling statement due to conflict with recovery`), so raise
  `max_standby_streaming_delay` for the verify replica or run the audit check
  with `--checks audit` at a quiet time. Each of its statements is also subject
  to `--statement-timeout`; raise it if a very large chain needs longer.
- The sample needs one extra query that orders the live `blobs` rows by a
  seeded md5 key to find the cut-off for `ceil(ratio × rows)`; PostgreSQL keeps
  only that many keys while sorting.

## Retention

Retention (6.13, prune job in v0.2) removes interval rows on purpose and
reclaims content. The tree check does not expect a file in `path_versions` at
a version that lies in one of its `pruned_ranges` rows, and the full interval
checks do not ask for intervals opened or closed by changes inside such a
range. `blobs` rows with `reclaimed_at` set are left out of the content
sample and still count as registered for `blob_not_registered`.

The retention tables themselves are checked too (all part of the `tree`
check):

| problem kind | when | what is wrong |
|---|---|---|
| `blob_reclaimed` | every run, at the rebuilt versions of `--ref`; with `--full` for every `path_versions` row of **every line** (on `--ref`, a file and blob already reported at a rebuilt version is not reported again) | the row names content whose every `blobs` row (any level) has `reclaimed_at` set and `purged_at` NULL: a version still shows content that retention deleted. A row that is not reclaimed, or is purged (an admin hard delete, also one after a reclaim), means it is not a retention problem; content no row names can be reclaimed freely and is not reported |
| `interval_in_pruned_range` | `--full`, every line | a `path_versions` row of a file overlaps one of its `pruned_ranges` rows (both `[from_seq, to_seq)`, a live row's NULL `to_seq` counts as infinity; an interval ending exactly at the range's `from_seq` does not overlap) |
| `bad_pruned_range` | `--full`, every line | `from_seq >= to_seq` |
| `pruned_range_overlap` | `--full`, every line | a range of a file starts before **any** earlier range of the file ends, not only the previous one: `[1,10)`, `[2,3)`, `[5,6)` reports both later ones (adjacent ranges are fine) |
| `pruned_change_count` | `--full`, every line | `change_count` is not the number of `changeset_files` rows of the file with `seq` in `[from_seq, to_seq)` |
| `pruned_range_has_delete` | `--full`, every line | the file is deleted (`op = 3`) inside the range; a delete at `to_seq` is fine |
| `pruned_latest_version` | `--full`, every line | the range holds the file's latest version on its line, which 6.13 step 2 always keeps (open or closed): no `path_versions` row of the same file on the same line has `from_seq >= to_seq`, or `to_seq` is past the line's `head_seq`. A file deleted at `to_seq` and never added back counts: its closed interval up to the delete is its latest version. `detail` gives the range and which of the two it is |
| `blob_reclaimed_draft_ref` | `--full`, every draft | content still used outside `path_versions` was reclaimed (6.13 step 4), "reclaimed" meaning the same as for `blob_reclaimed`. The users that count are the ones the reclaim job counts: drafts in state 1–4 (open, in review, mergeable, conflicted), and abandoned/expired drafts (6/7) whose `closed_at` is within the 30-day restore window **plus one day** (the job's clock-skew margin); through those drafts, `draft_files.base_blob` / `new_blob`, `draft_file_revs.base_blob` / `new_blob`, `draft_conflicts.base_blob` / `target_blob` / `draft_blob`, and `uploads.sha256` of uploads in state 1–4 whose `expires_at` has not passed. Merged and folded drafts, drafts closed longer ago, voided or expired uploads do not count. `chain` is `draft/<id>`, `seq` the row's draft revision (0 for an upload), `path` the file (empty for an upload); `detail` starts with the table and column (or `uploads.sha256 of <upload_id> (state, expires)`) and gives the draft's state |

The `--full` ones are not limited to `--ref`: their problems name the line in
`chain` (summary: `kind line@seq path`), or the draft as `draft/<id>` for
`blob_reclaimed_draft_ref` (summary: `kind draft/<id>@rev path`). `seq` is the
offending row's `from_seq`, or the delete's version. In the summary line a
`blob_reclaimed` or `blob_reclaimed_draft_ref` with a line or draft name shows
no hash; the hash is in the problem's `blob` in the JSON report.

`--full` runs its queries one after another, not in one snapshot. If the
retention prune or reclaim job runs at the same time, a check can see one
table before the job's change and another after it and report a problem that
is not there (for example the interval checks read a file's intervals before
the prune removed them, and the retention checks read the `pruned_ranges` row
it wrote after).
Pause the retention jobs during `--full`, or re-run once to confirm before
acting on a retention problem.

### Not covered

These retention rules (6.13) are not checked; a run can pass with them
broken:

- **Content is deleted only after the grace period**: the reclaim clears
  `reclaim_after` when it sets `reclaimed_at`, so afterwards there is nothing
  left to compare the reclaim time against.
- **Versions the export rules keep** (6.13 step 2: a version that was exported
  to git as an ordinary file because the path was not under a retention rule
  then, 12.11): telling them apart needs the retention rules of the time
  matched against each path, which a SQL check cannot do. Only the latest
  version (`pruned_latest_version`) is checked among the versions step 2
  keeps.

Cost: the `pruned_ranges` checks read that table in full and, per range, can
probe `path_versions` by its primary key (`ref_id, path_id, from_seq`) and
`changeset_files` by `cf_path_hist` (`path_id, ref_id, seq`); with many
ranges the planner may hash-join `path_versions` instead. `blob_reclaimed`
under `--full` scans `blobs` in full (there is no index on
`reclaimed_at IS NOT NULL`) for content with only reclaimed rows, then looks
each one up in `path_versions` through `pv_blob`. On a large database a
partial index such as
`CREATE INDEX … ON blobs (sha256) WHERE reclaimed_at IS NOT NULL` would avoid
that scan; this build does not add one. `blob_reclaimed_draft_ref` does the
same `blobs` scan once more, reads every draft in state 1–4 or 6/7 through
`drafts_expiry` (the `closed_at` window is a filter, so every abandoned or
expired draft ever is read, one small row each), and reaches `draft_files`,
`draft_file_revs`, `draft_conflicts` and `uploads` of the drafts that count
through their `draft_id` keys: the working set of open drafts plus 31 days of
closed ones, not the tables' history.

## Levels

`level_coverage` checks that content is stored at least at the level its path
has **now** (13.4, #148). Content is stored per `(sha256, level)` and only
deduplicated within a level; after a directory's level is raised, the
reclassify job copies its history and drafts to the new level.

| | default (`--ratio`) | `--full` |
|---|---|---|
| population | every distinct (file, content) pair referenced by a `path_versions` row of **any line**, or, for a draft that can still be merged (state open, in review, mergeable, conflicted), by its `draft_files` rows (`new_blob`, and `base_blob`: the common ancestor of the three-way merge) or its `draft_file_revs` rows (`new_blob` of every revision, what `draft/<id>@rN` reads) | same |
| checked | the pairs whose seeded md5 key falls under `--ratio` (at least one) | all |

Uploads are not part of the population: an upload has no `blobs` row until a
draft write uses it, and from then on the draft's rows above name it.

For each checked pair the path's level is computed from the current policy:
the newest `policy_sets` row of each repo and its `policy_rules`, compiled with
`internal/core/policy` (the code `humd` decides with) at `policy_head.version`.
A set with no rules and no default level is a removed policy file. With no
policy at all every path has the deployment default level, and content written
before levels (all at level 1) passes.

| problem kind | what is wrong |
|---|---|
| `level_not_covered` | the content's highest live `blobs` row (not purged, not reclaimed) is below the path's level. `path`, `blob` (sha256) and, in `detail`, the level needed and the levels it is stored at; `(referenced by open drafts only)` when no line references it. A row **above** the path's level is fine. Content with no live row at all is not reported here (the tree check's `blob_not_registered` / `blob_reclaimed`, or a purge) |

The listed problems (and `pending` entries) are the first `MaxProblems` by
path, then hash; the rest are counted in `truncated` (the note gives the total
pending).

**Reclassify in progress**: a `level_not_covered` is listed in the check's
`pending` (detail names the job), noted, and counted in the summary as
`pending reclassify`, but **does not fail the run**, when the reclassify job
that decides the path is still pending or running **and** its `to_level` is
at least the level the path needs: the backfill to the new level has not
finished, and until it has, reads fall back to the lower copy and are still
decided at the new level. The job that decides a path is the one with the
**longest prefix** covering it among all jobs that were not superseded
(state 4), finished or not. So:

- a done (3) or failed (5) job excuses nothing, and a done or failed job on
  `/a/b/` is not hidden by a job on `/a/` that is still running: `/a/b/x`
  below its level fails;
- a job's prefix ends in `/`, so a job on `/a/` does not cover `/ab/x`;
- a job to a level below what the path needs now excuses nothing.

This relies on the policy merge creating one job for every prefix whose
**effective** level changed, as `reclassify_jobs.prefix` says.

**Policy files**: `/<repo>/.hum/policy.yaml` and `/<repo>/.hum/merge.yaml`
have the highest level the repo's policy names (`LevelOf` lifts them, so that
nobody who cannot read every level of the repo can read its rules). Raising
any prefix of the repo therefore raises them too, but no job is on their
prefix, so right after a policy change they would fail on every run. They are
also excused by **any** pending or running job under `/<repo>/` whose
`to_level` reaches their level (detail: `policy file: excused by any
unfinished job of its repo`). Once those jobs are done, the policy files'
history must be at the raised level as well; if the backfill does not copy
it, this check reports them.

The level config is `core.DefaultLevelConfig()` (0 public, 1 internal,
2 restricted; paths default to internal), the same as `humd` without
`HUM_LEVELS_FILE`. `humverify` has no flag for a levels file yet (the library
takes `Options.Levels`). With the default config the check first reads
`levels_used`: a level there that the default config does not know means the
deployment runs with its own levels file, and the check ends with `error`
rather than guessing. A policy naming a level the config does not know cannot
be compiled; that too ends the **whole check** with `error` (one bad policy
file in one repo stops the check for every repo), not with a problem entry.

The check reads in **one repeatable-read, read-only transaction** (policy, jobs,
references, blobs), so a merge that changes the policy and creates its jobs is
seen whole or not at all.

Cost and when to run it:

- One statement groups `path_versions` of every line, plus open drafts'
  `draft_files` and `draft_file_revs`, by `(path_id, blob)`. It scans
  `path_versions` in full in **both** modes; the sample only saves the
  `blobs` lookups. The rows are not sorted on the server; humverify keeps
  only the capped problem lists in memory and sorts those. The server still
  holds the grouping (hash or sort, spilled to disk past `work_mem`) and the
  transaction's snapshot for the whole run.
- On a large database run it **at a quiet time** and on the replica, like
  `--full`.
- The transaction sets its own `statement_timeout` with `SET LOCAL`
  (`Options.LevelsStatementTimeout`, default 10 minutes, overriding
  `--statement-timeout` for this check; there is no humverify flag yet). A
  statement past it ends the check with `error`.
- After a policy change, run it with `--full`: a sample only looks at
  `--ratio` of the references, so most of what the change raised is not
  looked at.

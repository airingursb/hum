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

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
| `tree` | `--versions` (5, head included) versions of `--ref` rebuilt from `changeset_files` and compared file by file and directory by directory with `path_versions` / `dir_versions` | same rebuilt versions, **plus** every interval row of the line checked against the change log (each interval starts at a change writing it and ends at a change replacing it; overlaps; bounds) |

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

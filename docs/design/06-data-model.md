# 6. Data model

Only three kinds of hum data are "real"; everything else can be recomputed from them:

| Real data | What it is | How it is stored and used |
|---|---|---|
| Change log | Changes on each line (mainline main, release lines, legacy history lines) are numbered consecutively in order; one merge is one changeset, written `main@1043` | Each changeset carries a chained hash (each hash includes the previous one), so altering anything in the middle breaks everything after it |
| Interval table | `path_versions` records "what content a file has between version X and version Y" | Reading a file at a version or listing a directory at a version is one indexed query. No git-style tree objects are stored |
| Content objects | The file content itself | Stored by sha256 in the object store (any S3-compatible one works; local disk or MinIO for development); identical content is stored once. PG only registers metadata such as size and git sha1 |

Drafts, keys, idempotency records, audit records and pending events are state used for writes and administration. They live in the same PG database.

One exception is paths configured with "keep only the latest few versions" (6.13): their change log is kept in full and the hash chain stays intact, but interval rows and content of older versions are reclaimed by a background job, leaving only a "K changes happened here" record. This is opted into per path; it is not data loss.

hum creates its own tables: the deployer provides an empty PG database (or an empty schema in one), and `humd` runs the migration files under `migrations/` at startup with goose (a Go schema migration tool). Whether hum's database gets its own instance or shares an instance with other systems is up to the deployer; a dedicated instance is recommended, for the reasons in the last row of 6.12.

> This section is the end-state design and has more tables than v0.1. Which tables v0.1 actually creates and which columns each has follow `migrations/0001_init.sql`; differences are noted under each table, and the reasons are in `docs/DECISIONS.md`.

## 6.1 Tables at a glance

The "scale" column is estimated for a write-heavy deployment: for example a large knowledge-base repo written by many background programs and agents at once, with tens of thousands of merges a day, a few files per merge, and millions of files on the trunk. Only the relative scale between tables is given here; read volume and peak multipliers are assumptions. The last column says whether this weekend's v0.1 creates and uses the table.

| Group | Table | What it holds | Scale (estimate) | v0.1 |
|---|---|---|---|---|
| Lines and change log | `refs` | Each line's head seq, head hash, version counter for compare-and-swap, frozen flag | Tens of rows | Created, used (only main and imported legacy history lines) |
| Lines and change log | `pointers` | "Pointers" to a version of a line: the green line `main-green`, tags | Tens to thousands of rows | Not created (fields defined here first; the green line starts in v0.2, see D3, D25 in docs/DECISIONS.md) |
| Lines and change log | `changesets` | Changeset metadata, provenance (person, key, session, model, ticket), chained hash | One row per merge | Created, used |
| Lines and change log | `changeset_files` | Which files each changeset changed, content hashes before and after, whether it was auto-merged | Merges × average files per merge | Created, used |
| File state | `paths` | Path registry (files and directories), with a "case-folded name" | Same order as trunk file count (millions) | Created, used |
| File state | `path_versions` | Interval table: what content a file has in the version range [from_seq, to_seq) | Same order as changeset_files | Created, used |
| File state | `dir_versions` | Intervals in which a directory exists, and how many entries it has | Far fewer than files | Created, used |
| Content | `blobs` | Content object registry: size, compressed size, git sha1, line count, confidentiality level, scan state | At most changeset_files (identical content registered once) | Created, used |
| Content | `uploads` | Upload staging: per draft; content goes here before it is attached to a path | Same order as open drafts | Created, used (streaming upload only) |
| Drafts | `drafts` | Drafts: base, state, what it is stacked on, what it merges into, which revision it forked from, expiry | Thousands open at once; kept 1 year after merge or expiry | Created, used |
| Drafts | `draft_scopes` | Path scope declared when opening a draft (also used for active-change hints) | A few rows per draft | Created, used |
| Drafts | `draft_files` | What the draft looks like now: one row per changed path | A few to a few hundred rows per draft | Created, used |
| Drafts | `draft_revisions` | One revision row per submitted change | A few to a few dozen rows per draft | Created, used |
| Drafts | `draft_file_revs` | Which files each revision changed (stored per file, not as one JSON column) | A few times draft_files | Created, used |
| Drafts | `draft_conflicts` | Unresolved conflicts on a draft (structured, for agents to act on) | Very few | Created, used |
| Drafts | `approvals` | Approvals, bound to (draft, revision, each file's content hash at the time) | A few rows per revision | Not created (section 14, see D25) |
| Drafts | `attestations` | Verification evidence: which check ran, on which revision and base version, where the result is | A few rows per revision | Not created (fields defined here first, see D25) |
| Access and audit | `access_keys` | Access keys: path scope, allowed ops, expiry, issuer, which session it is for | Thousands of rows (short-lived session keys cleaned periodically after expiry) | Created, used |
| Access and audit | `idempotency_keys` | Idempotency records: located by (principal, method, path, client-supplied key), storing the request body hash and the result at the time | Same order as write requests, kept 14 days | Created, used |
| Access and audit | `audit_log` + `audit_chain_head` | Audit records (writes and admin ops), each storing the previous record's hash to form a chain | Same order as write requests; partitioned monthly, kept long-term | Created, used (not partitioned yet) |
| Access and audit | `outbox` | Pending events, written in the same transaction as the business write | Same order as write requests, kept 30 days after delivery | Created, used |
| Access and audit | `webhooks` | Push endpoints, with each endpoint's delivery progress | Tens of rows | Created, used (the separate `webhook_deliveries` was folded into this table, see D19) |
| Rules | `merge_rules` | Per-path merge strategy (three-way / append-only / regenerate…), compiled from `.hum/merge.yaml` | Hundreds of rows | Created, used (three-way and append-only) |
| Rules | `acl_rules` | Directory permissions and confidentiality levels, compiled from `.hum/policy.yaml` (section 13) | Hundreds of rows | Not created (v0.1 only checks the key's path scope and ops, see D25) |
| Retention (6.13) | `retention_rule_sets` | Each time the `retention:` section of `.hum/merge.yaml` is merged, one row records "this set applies from seq N"; removing the section also records a row (0 rules) | Tens to hundreds of rows | Created, used (compile only, no prune) |
| Retention (6.13) | `retention_rules` | Per-path retention: keep the latest N versions, the latest N days, whether to export to git. Old rule sets are not deleted; export and prune ask "which rule set applied at seq N" | Hundreds to thousands of rows | Created, used (export skips these paths) |
| Retention (6.13) | `pruned_ranges` | Pruned version ranges: a path existed throughout [from_seq, to_seq), had K changes, content reclaimed | One or two rows per path with a policy (adjacent ranges merge into one row) | Table created, always empty in v0.1; the prune job is in v0.2 (see D32) |
| Retention (6.13) | `retention_progress` | Which seq the prune job has reached for each repo, and when the last full sweep by days ran | One row per repo | Table created, always empty in v0.1, used in v0.2 (see D32) |
| Git bridge and derived data | `repos` | Repos: a top-level prefix in the namespace, with import source, export target, legacy history line, mode (sections 5 and 12 call it a "mount") | Tens of rows | Created, used |
| Git bridge and derived data | `git_map` | git commit ID → changeset | Same order as imported old commits; tens of thousands to hundreds of thousands of rows from the start | Created, used |
| Git bridge and derived data | `git_commits`, `export_trees` | Raw metadata of old commits; the exporter's git tree hash for each directory | Old commits; directories | Created, used (section 12) |
| Git bridge and derived data | `bridge_jobs` | Progress and results of background jobs such as import and export | One row per import or export | Created, used (see D22) |
| Git bridge and derived data | `snapshots` | Snapshot bundle registry (section 8) | A few kept per commonly used prefix | Not created (see D25) |
| Git bridge and derived data | `leases` | Background job leases: which instance runs which background job when there are several | Tens of rows | Created, used |

## 6.2 General conventions

| Convention | How | Why |
|---|---|---|
| One namespace per deployment | No tenant column in tables. One `humd` deployment is one tree; top-level directories are "repos" (`/hum/`, `/kb/`). Add a column if multi-tenancy is needed later (to be confirmed) | hum is self-hosted, one deployment per team; skip the complexity of a tenant column on every table for now |
| No foreign keys | "Which table it references" is written in the field description; orphan rows are found by a verify job (section 16) | Hot-path tables take many writes; foreign key checks take locks and slow down the merge transaction; they also get in the way when partitioning large tables later |
| Hashes | Both sha256 and sha1 are stored as `bytea` (32 / 20 bytes). The API writes them as `sha256:<64 hex digits>` | Half the space of hex text, smaller indexes |
| IDs | The seq `seq` is `bigint`, starting at 1 on each line and increasing by one; drafts, keys, uploads and so on use "prefix + ULID" text (ULID: a time-sortable 128-bit random ID). Prefixes are `d_` draft, `k_` key, `u_` upload, `wh_` push endpoint, `j_` import/export job, and later `ap_` approval, `at_` verification evidence, e.g. `d_01JF…`, `k_01JF…` | The seq shows newer vs. older at a glance; ULIDs need no central issuer and sort by time for paging. The key prefix is `k_`, see D4 in docs/DECISIONS.md |
| Enums | Always `smallint`; the meaning of each value is in the field description and defined as constants in Go | Easier to add values than a PG enum type; no type change needed |
| Time | `timestamptz`, always stored in UTC; times that go into hashes are RFC 3339 UTC text with microsecond precision | Hashes must be recomputable on any machine |
| Paths | Absolute paths that start with `/` and do not end with `/`, normalized to Unicode NFC (a rule that unifies how characters are written; macOS file names use NFD, and without normalization you get "two files that look the same"); no `..`, no control characters; at most 4,096 bytes in total and 255 bytes per segment | Aligned with git's rules, so export does not fail |
| Case-folded names | `name_fold` = the last path segment, first NFC, then Unicode case folding (in Go, `Fold` from `golang.org/x/text/cases`), then NFC again. Computed in the application and stored in the column; PG's `lower()` is not used | `lower()` only handles ASCII and cannot handle pairs like "Ä" and "ä". The algorithm is written into the migration notes; changing it later means recomputing the whole column |
| Migrations | goose SQL migration files, starting with `migrations/0001_init.sql`. The schema is agreed by all three people together on Saturday morning; after that, changes need all three to agree; later tables and columns go into new migration files, 0001 is not changed (D25) | See the split of work in section 19 |

## 6.3 Lines and change log

### refs: one row per line

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| ref_id | smallint | Primary key | Line ID; main is always 1 (the migration file pre-inserts this row) |
| name | text | Not null, unique | `main` / `release/2026-12` / `legacy/hum` |
| kind | smallint | Not null | 1 mainline, 2 release line (reserved in v0.1), 3 legacy history line (read-only) |
| fork_ref_id | smallint | Nullable | Which line a release line forked from (refs.ref_id) |
| fork_seq | bigint | Nullable | The seq on that line at the fork |
| head_seq | bigint | Not null, default 0 | Head seq; 0 means an empty line |
| head_hash | bytea | Not null | Chained hash of the head version; 32 zero bytes for an empty line |
| version | bigint | Not null, default 0 | Incremented on every move, used for compare-and-swap (see 7.4) |
| frozen | boolean | Not null, default false | Writes frozen (during a migration cutover window or an incident) |
| frozen_reason | text | Nullable | Why it was frozen and who froze it |
| created_at | timestamptz | Not null |  |

Why `version` and `head_seq` are separate: today both increase by one on every move, which looks redundant. But later, admin actions such as freeze, unfreeze and changing the fork must also make anyone computing a merge "discard and redo". A separate counter has clearer semantics, and compare-and-swap looks only at it.

### pointers: green line and tags

> v0.1 does not create this table (see D3, D25 in docs/DECISIONS.md); in v0.1 opening a draft only accepts mainline, and passing `main-green` or `tag/*` returns `INVALID_ARGUMENT`. The fields are defined here first.

The green line (`main-green`) points to "the latest mainline version that passed checks"; a tag points to a fixed version. They are not lines and have no changesets of their own; they only point to a version of some line. So they get a separate table instead of being stuffed into `refs`.

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| name | text | Primary key | `main-green`, `tag/v0.1` |
| kind | smallint | Not null | 1 green line (forward only), 2 tag (cannot move once created) |
| ref_id | smallint | Not null | Which line it points to |
| seq | bigint | Not null | Which version of that line it points to |
| version | bigint | Not null, default 0 | Compare-and-swap when moving the green line, so two background jobs cannot move it at once |
| moved_by | text | Not null | Who moved it (background job name or person) |
| reason | jsonb | Nullable | Which verification evidence the move was based on (list of attestation_id) |
| moved_at | timestamptz | Not null |  |

Index: `(ref_id, seq)`, for "which tags are on this version".

### changesets: one atomic change

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| ref_id, seq | smallint, bigint | Composite primary key | Which version of which line |
| hash | bytea | Not null, unique | Chained hash = sha256(previous hash ‖ this changeset's canonical encoding); encoding below |
| parent_hash | bytea | Not null | Hash of the previous changeset (32 zero bytes for the first) |
| kind | smallint | Not null | 1 normal, 2 revert, 3 import, 4 cherry-pick (take one change from another line), 5 placeholder left by permanent deletion. v0.1 uses only 1 and 3 |
| message | text | Not null | Message. Normalized at merge to UTF-8, `\n` line endings, trailing spaces and leading/trailing blank lines removed; used as-is when exporting to git (12.4) |
| author | text | Not null | Principal name: `user:<name>` for a person, `app:<name>` for a background program; taken from the key, request headers are not trusted. Imported old commits use the mapped identity, or `import:<email>` if no mapping |
| author_name | text | Not null | Display name snapshot, used for git export (12.4). Copied from the key at merge, taken from the git commit at import. A column the migration file has beyond the earlier 6.9, see D8 |
| author_email | text | Not null | Email snapshot, same purpose (D8). Export reads only the changeset and never looks back at the key (keys can be changed or revoked) |
| on_behalf_of | text | Nullable | Whom a background program writes for (recorded only when the key allows acting for others) |
| actor_kind | smallint | Not null | 1 person, 2 agent, 3 background program, 4 import (source unknown) |
| key_id | text | Nullable | Which key wrote it (access_keys.key_id); null for imports |
| agent_session | text | Nullable | Agent session ID, taken from the short-lived session key |
| agent_runtime | text | Nullable | `claude-code` / `codex` / …, taken from the key |
| agent_model | text | Nullable | Model name, taken from the key |
| ticket | text | Nullable | Ticket ID or requirement name (free text, hum does not interpret it) |
| labels | jsonb | Nullable | Extra labels the key issuer wrote into the key; only "string → string" is allowed. Example: an adopter's adapter writes `{"source":"sync-bot"}` |
| draft_id, draft_rev | text, int | Nullable | Which draft and which revision it was merged from |
| auto_merged_files | int | Not null, default 0 | How many files were auto-merged at merge time (for the review page and alerts) |
| approvals | jsonb | Nullable | Snapshot of approvals at merge time (who approved, which files were auto-passed by rules). Always null in v0.1 |
| file_count | int | Not null | How many files changed |
| created_at | timestamptz | Not null | Merge time, goes into the hash; truncated to seconds when exporting to git (12.4) |

Indexes: `(ticket) WHERE ticket IS NOT NULL`, `(agent_session) WHERE agent_session IS NOT NULL`, for "what did this ticket / this session change".

Canonical encoding for the chained hash (first version, written as text line by line, files sorted by path bytes). Null values are written as `-`; the message and labels do not go into the encoding directly but via their sha256, to avoid ambiguity from newlines and escaping:

```
hum-changeset-v1
ref main
seq 1043
parent 9f2c...e1            (hex of parent_hash)
kind 1
author user:alice
on-behalf-of -
actor 2
key k_01JF...
session s_7f3a...
runtime claude-code
model claude-opus-5-5
ticket HUM-12
draft d_01JF... 3
created 2026-12-19T10:00:00.123456Z
message-sha256 4b1d...      (sha256 of message bytes, hex)
labels-sha256 -             (sha256 of labels as JSON with sorted keys, or -)
file /hum/README.md M 1a2b... 3c4d... 1 1
file /hum/docs/new.md A - 5e6f... - 1
file /hum/old.txt D 7a8b... - 1 -

hash = sha256(parent_hash || utf8(the text above, lines joined by "\n", trailing "\n"))
op letters: A add, M modify, D delete, P mode only
mode numbers: 1 normal, 2 executable, 3 symlink, 4 gitlink (external submodule)
```

Note that `approvals` and `auto_merged_files` do not go into the hash: they are notes recorded along with the merge, not "what changed". The encoding has a version (`hum-changeset-v1`); a future encoding change applies only to new changesets, and recomputation follows each row's own version.

### changeset_files: which files each changeset changed

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| ref_id, seq, path_id | smallint, bigint, bigint | Composite primary key | Which changeset, which path (paths.path_id; files only, not directories) |
| op | smallint | Not null | 1 add, 2 modify, 3 delete, 4 mode bits only (called `chmod` in the API) |
| old_blob | bytea | Nullable | sha256 before the change (null for add) |
| new_blob | bytea | Nullable | sha256 after the change (null for delete) |
| old_mode, new_mode | smallint | Nullable | 1 normal (100644), 2 executable (100755), 3 symlink (120000), 4 external submodule (160000) |
| merge_kind | smallint | Not null, default 0 | How this file's result came about: 0 taken directly from the draft, 1 auto-merged by three-way merge, 2 merged as append-only, 3 merged by structural merge (later), 4 merged by syntax-tree merge (later) |
| renamed_from | bigint | Nullable | Rename source path_id detected afterwards by a derivation job (not filled at merge; always null in v0.1) |

Index: `cf_path_hist (path_id, ref_id, seq DESC)`, to look up a file's history and "who touched these paths in a version range".

## 6.4 File state: path registry and interval table

### paths: path registry

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| path_id | bigint | Primary key, auto-increment (identity) |  |
| path | text | Not null | Full NFC-normalized path, e.g. `/hum/internal/merge/diff3.go`; the root is `/` |
| is_dir | boolean | Not null | Directory or file |
| parent_id | bigint | Nullable | path_id of the containing directory; a top-level directory's parent is the root `/`; only the root row is null |
| name | text | Not null | Last segment |
| name_fold | text | Not null | Case-folded form of the last segment (6.2) |
| depth | smallint | Not null | Depth (root is 0; top-level directories, i.e. repos, are 1) |

Constraints and indexes: `UNIQUE (path, is_dir)` (not unique on path alone: the same name can be a file at one point in history and a directory later, each with its own row; only one can be live at a time, enforced by the checks at merge); `(parent_id)`; `(path text_pattern_ops)`, to find all paths under a prefix (directory history, export). The root `/` row is pre-inserted by the migration file.

The path registry only grows and is independent of versions, so paths are registered outside the merge transaction first (`INSERT … ON CONFLICT DO NOTHING`), and the transaction uses only path_id. Unused path rows left behind by a failed merge are harmless.

### path_versions: interval table

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| ref_id, path_id, from_seq | smallint, bigint, bigint | Composite primary key | The version from which it has this content |
| to_seq | bigint | Nullable | Up to which version (exclusive); null = still live |
| parent_id | bigint | Not null | Redundant copy of the containing directory, for listing directories |
| name_fold | text | Not null | Redundant copy, for the unique index that forbids "two files in one directory differing only by case" |
| blob | bytea | Not null | Content sha256 |
| mode | smallint | Not null | Same as changeset_files |
| size | bigint | Not null | Redundant copy of the size, so listing a directory need not query blobs |

Indexes:

- `pv_head_dir (ref_id, parent_id) WHERE to_seq IS NULL`: list a directory at the latest version.
- `pv_dir_hist (ref_id, parent_id, from_seq)`: list a directory at a historical version.
- `pv_live_name UNIQUE (ref_id, parent_id, name_fold) WHERE to_seq IS NULL`: "currently live" files in one directory cannot share a case-folded name. This is the last line of defense; the main check is in the merge algorithm (7.4), because it must also cover "a file and a directory with the same name", and one index cannot span two tables.
- `pv_blob (blob)`: "is this content still used by any version", needed by the retention prune (6.13 step 4, v0.2) and general garbage collection (v0.3). v0.1 queries do not use it, but adding it later to the largest table is slow, so it is created now; the write cost is checked in the load test (see D32).

Deleting a file just closes its interval (fills in `to_seq`); no new row is written. Changing only the mode bits also closes the old interval and opens a new one (same content hash). When "Foo.ts is renamed to foo.ts" in the same changeset, **close the old interval first, then write the new one**, or the unique index will block it.

### dir_versions: intervals in which a directory exists

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| ref_id, dir_id, from_seq | smallint, bigint, bigint | Composite primary key | dir_id is the paths row with is_dir = true |
| to_seq | bigint | Nullable | Null = still exists |
| parent_id | bigint | Not null | Parent directory |
| name_fold | text | Not null | Same as above |
| live_children | int | Not null | Number of direct entries (files + subdirectories); maintained only on the live row |

Indexes: `dv_head_dir (ref_id, parent_id) WHERE to_seq IS NULL`, `dv_dir_hist (ref_id, parent_id, from_seq)`, `dv_live_name UNIQUE (ref_id, parent_id, name_fold) WHERE to_seq IS NULL`.

Like git, empty directories are not stored: when the last entry in a directory is deleted, the directory's interval is closed too; if a file is placed there later, a new interval opens. The root `/` has no intervals.

## 6.5 Content: registry and upload staging

### blobs: content object registry

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| sha256, level | bytea, smallint | Composite primary key | The same content is stored once per confidentiality level; no dedup across levels (against probing, see 8.3) |
| size | bigint | Not null | Original size |
| stored_size | bigint | Not null | Actual size in the object store |
| compression | smallint | Not null | 0 none, 1 zstd. Proposal: do not compress files over 100 MB (mostly already-compressed binaries; we do not want to recompress 2 GB synchronously when attaching to a path) |
| git_sha1 | bytea | Not null | sha1("blob " ‖ decimal size ‖ "\0" ‖ content), so git export need not reread the content |
| is_text | boolean | Not null | Whether it can be three-way merged as text and read by line (reading non-text by line returns `NOT_TEXT`) |
| line_count | int | Nullable | Number of text lines (returned as the total when reading by line; computed and backfilled on the first read by line) |
| scan_state | smallint | Not null, default 0 | 0 not scanned (v0.1), 1 pending scan, 2 clean, 3 suspected secret, 4 released by an admin |
| purged_at | timestamptz | Nullable | After permanent deletion only this row stays as a record (later, 13.9) |
| reclaim_after | timestamptz | Nullable | Set when the retention prune job deletes the interval rows referencing it: after this time, check again "is there any other reference"; if not, delete the object (6.13). Used in v0.2 |
| reclaimed_at | timestamptz | Nullable | When the content was reclaimed by retention; recorded separately from `purged_at` (permanent deletion by an admin), and the two return different error codes when read (`VERSION_PRUNED` and `PURGED`, both 410). Used in v0.2 |
| created_at | timestamptz | Not null |  |

Index: `blobs_reclaim (reclaim_after) WHERE reclaim_after IS NOT NULL AND reclaimed_at IS NULL`, for the prune job to find due content (used in v0.2, created in v0.1, see D32).

Location in the object store: `blobs/l{level}/{first two}/{third and fourth}/{sha256 hex}`, with a `.zst` suffix if compressed. Confidentiality level `level`: 0 public, 1 internal, 2 restricted (names and the number of levels are defined in section 13; everything is 1 in v0.1).

### uploads: upload staging

A more direct approach would be to upload content by hash into global storage first. The problem is that at that point we do not yet know which directory it will be attached to or which confidentiality level it belongs to, and "does the server have this content" could be used to probe whether someone else's repo has a certain file. So content goes first into "this draft's own staging area", and is archived only after the change is submitted, attached to a path and its level is set (flow in 7.3; the endpoints hang under the draft, see D12).

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| upload_id | text | Primary key | `u_` + ULID |
| draft_id | text | Not null | Which draft it was uploaded to; other drafts cannot use it |
| key_id | text | Not null | Who uploaded it |
| sha256 | bytea | Not null | Hash declared by the client |
| size | bigint | Not null | Size declared by the client (git sha1 needs the size up front) |
| state | smallint | Not null | 1 receiving, 2 fully received pending verify, 3 verified, 4 attached to a path, 5 void (hash mismatch, expired) |
| staging_key | text | Not null | Staging location in the object store `staging/{draft_id}/{upload_id}` |
| multipart_id | text | Nullable | S3 multipart upload ID for direct chunked upload (later, for uploads over 100 MB) |
| git_sha1, is_text, compression, stored_size | — | Nullable | Computed during verify, copied into blobs on archive |
| created_at, expires_at | timestamptz | Not null | Uploads never attached to a path are reclaimed after expiry (proposal: 7-day grace period; v0.1 does not reclaim staging) |

Indexes: `(draft_id, sha256)`, to find content this draft uploaded by hash when submitting a change; `(state, expires_at)`, for the reclaim job.

## 6.6 Drafts

### drafts

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| draft_id | text | Primary key | `d_` + ULID |
| ref_id | smallint | Not null | Which line it finally merges into (v0.1 has only main) |
| base_seq | bigint | Not null | Which version of the line work started from (when stacked on another draft, that draft's base) |
| base_from | smallint | Not null | How the base was chosen: 1 latest mainline, 2 green line (reserved in v0.1), 3 explicit version. Recorded only; the merge algorithm ignores it |
| stacked_on | text | Nullable | Which draft it is stacked on: the "bottom" this draft sees is that draft's current state |
| stacked_on_rev | int | Nullable | Which revision of that draft it last caught up to |
| target_kind | smallint | Not null, default 1 | Where it merges when done: 1 into a line (ref_id), 2 into the parent draft (= stacked_on; this is a "child draft", reserved in v0.1) |
| forked_from, forked_from_rev | text, int | Nullable | Which draft and revision it forked from (reserved in v0.1) |
| rev | int | Not null, default 0 | Current revision number; incremented per submitted change, used for compare-and-swap (mismatch returns 412 `REV_MISMATCH`) |
| state | smallint | Not null | 1 in progress, 2 in review, 3 mergeable, 4 conflicted, 5 merged, 6 abandoned, 7 expired, 8 folded into parent draft (state machine in 7.1). v0.1 uses 1, 4, 5, 6, 7 |
| review_requested | boolean | Not null, default false | Whether review was requested; after a new revision is submitted, it goes back to "in review" based on this. Always false in v0.1 |
| title | text | Nullable |  |
| owner | text | Not null | Principal name (from the key) |
| key_id | text | Not null | Key used to open the draft |
| agent_session, agent_runtime, agent_model | text | Nullable | From the key; conflict events are pushed back to the original session by this |
| ticket | text | Nullable |  |
| kind | smallint | Not null, default 1 | 1 normal, 2 temporary draft created by a direct commit in the background (7.8, after v0.1) |
| last_active_at | timestamptz | Not null | Last time a change was submitted, synced or the draft was read; active-change hints use it to judge staleness |
| expires_at | timestamptz | Not null | Default 14 days after the last change |
| merged_seq | bigint | Nullable | Which version it merged into |
| merged_unchanged | boolean | Not null, default false | true = every file equals mainline `main@merged_seq`; the draft closed as "merged" without producing a changeset (7.4 step 7a, 7.14). A column the migration file has beyond the earlier 6.9, see D29 |
| closed_at | timestamptz | Nullable | When it reached a terminal state; abandoned or expired drafts can be restored within 30 days |
| created_at, updated_at | timestamptz | Not null |  |

Indexes: `(stacked_on) WHERE stacked_on IS NOT NULL` (when a lower draft changes, find drafts stacked on it); `(state, expires_at)` (expiry job); `(agent_session)`; `(owner, state)`.

Why "stacked drafts" and "child drafts" share the column `stacked_on`: both see another draft as their "bottom", and catching up with that draft works the same way (7.6); the only difference is where they merge when done, distinguished by `target_kind`. One less set of logic.

### draft_scopes: path scope declared when opening a draft

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| draft_id, prefix | text, text | Composite primary key | Ending in `/` means a directory prefix (`/hum/internal/merge/`); otherwise a single file. v0.1 does not support wildcards |

Index: `(prefix text_pattern_ops)`, for prefix queries like "is someone else's declared scope inside the scope I asked for" (6.10).

Rules: the scope must fall within the key's path scope; changes submitted to a draft outside its scope are rejected outright (`OUT_OF_DRAFT_SCOPE`, with widening the scope as the next command). The scope has three uses: checking permissions right at the start; active-change hints; predicting conflicts early.

### draft_files: what the draft looks like now

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| draft_id, path_id | text, bigint | Composite primary key |  |
| base_blob | bytea | Nullable | The path's content in the draft's "bottom" when the draft first touched it (null = did not exist then). It is the "common ancestor" for three-way merge at merge time |
| base_mode | smallint | Nullable |  |
| new_blob | bytea | Nullable | New content in the draft; null = delete |
| new_mode | smallint | Nullable |  |
| rev | int | Not null | Which revision last changed it |

Index: `df_path (path_id)`, for active-change hints to find "which other drafts changed this file".

### draft_revisions and draft_file_revs: each revision

| Table.field | Type | Constraint / default | Description |
|---|---|---|---|
| draft_revisions.draft_id, rev | text, int | Composite primary key |  |
| draft_revisions.kind | smallint | Not null | 1 submit changes, 2 sync to a new base (auto-merge), 3 resolve conflicts, 4 child draft folded in (reserved in v0.1), 5 catch up with the lower draft, 6 fork created (reserved in v0.1) |
| draft_revisions.author, key_id, agent_session | text | author not null | Who submitted this revision (the child draft's author when a child draft is folded in) |
| draft_revisions.base_seq | bigint | Not null | The draft's base version at this revision |
| draft_revisions.message | text | Nullable | What this round changed (for review) |
| draft_revisions.idem_key | text | Nullable |  |
| draft_revisions.created_at | timestamptz | Not null |  |
| draft_file_revs.draft_id, rev, path_id | text, int, bigint | Composite primary key | This revision changed this file |
| draft_file_revs.base_blob, new_blob, base_mode, new_mode | — | Nullable | This file's state after this revision (same meaning as draft_files) |

Why not store what each revision changed as one JSON column on `draft_revisions`, but split it into `draft_file_revs`: forking (copying from revision r), reading a historical draft revision (`draft/d_…@r3`), and reviewing "what changed between revisions 2 and 3" all need "what each file was at revision r". Stored per file, that is "for each path, the last row with rev ≤ r", one query; stored as JSON, the application would have to replay revisions one by one.

### draft_conflicts: unresolved conflicts

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| draft_id, path_id | text, bigint | Composite primary key | At most one per path at a time |
| rev | int | Not null | Which revision it was found on |
| kind | smallint | Not null | Conflict kind (numbers from the table in 7.5): 1 both modified, 2 modify/delete, 3 both added, 4 binary, 5 mode bits, 6 needs regeneration (reserved), 7 name collision differing only by case, 8 file/directory name collision, 9 lower draft is gone |
| against | text | Not null | What it conflicts with: `main@1042` or `draft/d_…@r5` |
| base_blob, target_blob, draft_blob | bytea | Nullable | The three sides' content: common ancestor (base), the side being merged into (target), the draft itself (draft). The three sides always use these three names, never ours / theirs, see D9 |
| detail | jsonb | Nullable | Conflict hunks (line numbers), the other colliding path, the command to regenerate, etc.; shape in 7.5 |
| created_at | timestamptz | Not null |  |

Can only be cleared by an "explicit resolve" (7.5): an ordinary submit that touches this path without saying "I am resolving the conflict" is rejected (409 `CONFLICT_UNRESOLVED`). This way an agent cannot accidentally overwrite the other side's change with its own stale content.

### approvals: approvals (fields defined here, rules in section 14)

> v0.1 does not create this table (see D25); v0.1 has no review, and a merge with a key lacking the `merge` op returns 403 `MERGE_NOT_ALLOWED` directly (D11).

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| approval_id | text | Primary key | `ap_` + ULID |
| draft_id, rev | text, int | Not null | Which revision was approved |
| reviewer, key_id | text | Not null | Who approved |
| reviewer_kind | smallint | Not null | 1 person, 2 agent (rules that "require a human" accept only 1) |
| decision | smallint | Not null | 1 approve, 2 request changes |
| files | jsonb | Not null | Each file's content hash at approval `{"/hum/a.go":"sha256:…"}`. For files later revisions do not touch, this approval still counts; for touched ones it does not (section 14) |
| comment | text | Nullable |  |
| created_at | timestamptz | Not null |  |

Index: `(draft_id)`. Using file hashes to decide "does it still count" means submitting a new revision never has to go back and update the approvals table.

### attestations: verification evidence

> v0.1 does not create this table (see D25); the fields are defined here first.

"The checks passed" only means something when bound to specific content. Evidence is bound to (draft, revision, base version), or to a version of mainline.

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| attestation_id | text | Primary key | `at_` + ULID |
| subject_kind | smallint | Not null | 1 the draft revision itself (the draft's view), 2 a mainline version, 3 merge result (what the draft revision looks like merged onto a mainline version; for human-review and high-risk directories) |
| draft_id, draft_rev | text, int | Nullable | Filled when subject_kind is 1 or 3 |
| ref_id | smallint | Not null |  |
| base_seq | bigint | Not null | 1: the base version of this draft revision; 2: the mainline version checked; 3: the mainline version at merge |
| check_name | text | Not null | Check name, e.g. `go-test`, `lint` |
| watch_prefixes | text[] | Not null | Which paths this check cares about (used when advancing the green line: if these paths have not changed since, the conclusion still holds) |
| status | smallint | Not null | 1 pass, 2 fail, 3 error (the check itself did not run), 4 skipped |
| view_hash | bytea | Nullable | Fingerprint of the checked content: sha256 of all (path, content hash) under watch_prefixes sorted by path; with it you can verify "it really ran on this content" |
| reporter, key_id | text | Not null | Who reported it; the key needs the `attest` op |
| self_reported | boolean | Not null | true = the agent ran it locally and attached it when submitting; review rules can accept only CI reports |
| url, summary | text | Nullable | Result link, one-line conclusion |
| created_at | timestamptz | Not null |  |

Indexes: `(draft_id, draft_rev)`; `(check_name, ref_id, base_seq) WHERE subject_kind = 2` (advancing the green line, 7.10). CI results on a mainline version do not get a separate table; they are just evidence with subject_kind = 2.

## 6.7 Keys, idempotency, audit records, events

### access_keys: access keys

Each key is like a "role card": which paths it can read and write, which ops it can do, whether it can merge on its own, when it expires. Long-lived person keys, long-lived service keys for background programs, short-lived session keys issued for an agent session, and read-only build keys are all rows in this table, just with different field values. The rules for issuing and verifying are in section 13.

A key stores two arrays, "path list + op list", rather than one JSON column plus some boolean columns: checking permission needs only "path prefix + op", and computing "is it a subset" when issuing a child key is simplest too (see D6). Key format, storing only the hash, and no caching: see D4.

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| key_id | text | Primary key | `k_` + ULID. A public ID that refers to this key in audit records, events and errors; unrelated to the key plaintext, which cannot be derived from it |
| secret_sha256 | bytea | Not null, unique | sha256 of the whole plaintext (including the `hum_` prefix). The plaintext is `hum_` + 43 base64url characters (32 random bytes), given only once at issue; the database does not store the original, and each request looks it up once |
| name | text | Nullable | Human-readable name |
| principal | text | Not null | Whom this key represents: `user:alice` / `app:sync-bot` |
| author_name, author_email | text | Not null | Name and email written into changesets and used for git export (12.4); child keys inherit the parent's. See D8 |
| kind | smallint | Not null | 1 long-lived person key, 2 long-lived service key, 3 short-lived session key, 4 read-only build key (reserved in v0.1) |
| paths | text[] | Not null | Which path prefixes it can touch: `/` means everything; ending in `/` is a directory, otherwise a single file. Example: `{/hum/docs/}` |
| ops | text[] | Not null | Which ops it can do. v0.1 accepts `read`, `write`, `merge` (merge on its own), `admin`, `issue` (issue keys for others); `review` (approve others' drafts), `attest` (report verification evidence), `act_for` (background program writes on behalf of a person, recorded as on_behalf_of) are reserved |
| max_level | smallint | Not null, default 1 | Highest confidentiality level it can touch (section 13; not checked in v0.1) |
| parent_key_id | text | Nullable | Which key issued it; a child key's paths, ops and expiry cannot exceed the parent's; revoking the parent revokes the children too |
| issued_by | text | Not null | Issuer (principal name) |
| agent_session, agent_runtime, agent_model, ticket | text | Nullable | Session ID is required on short-lived session keys; on write, provenance fields are taken from here, request headers are not trusted |
| labels | jsonb | Nullable | Labels added by the issuer (string to string), recorded into changesets as-is. Example: an adopter's adapter writes the account type |
| expires_at | timestamptz | Nullable | Required on short-lived session keys, proposal: at most 12 hours; nullable for long-lived keys |
| revoked_at, revoked_by, revoked_reason | timestamptz, text, text | Nullable | When, by whom and why it was revoked |
| last_used_at | timestamptz | Nullable | Updated roughly per minute, not on every use |
| created_at | timestamptz | Not null |  |

Indexes: `(principal)`; `(parent_key_id)` (revoking children along with the parent); `(agent_session)`; `(expires_at) WHERE revoked_at IS NULL` (cleanup).

A key is sent in the request header like this: `Authorization: Bearer hum_…`. The server does not cache keys; each request looks up `secret_sha256` once in the database (unique index, very cheap), so revocation takes effect on the next request (D4). If volume later requires caching, add it as "cache at most 30 seconds, drop on a `key.revoked` event". The first admin key does not go through the API; it is printed by running `humd bootstrap` on the server (D7).

### idempotency_keys: idempotency records

Idempotency: replaying the same request many times takes effect only once. A record is located by "principal + method + path + client-supplied Idempotency-Key"; the request body hash is stored in a separate column to catch the client bug "same key with a different body" (returns 422 `IDEM_KEY_REUSED`).

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| scope_hash | bytea | Primary key | sha256(principal name ‖ "\n" ‖ method ‖ "\n" ‖ route template ‖ "\n" ‖ Idempotency-Key) |
| principal, method, route, idem_key | text | Not null | Plaintext copy, for troubleshooting |
| request_sha256 | bytea | Not null | sha256 of the normalized request body |
| state | smallint | Not null | 1 in progress (placeholder), 2 done |
| locked_until | timestamptz | Nullable | How long an in-progress placeholder may hold (proposal: 60 seconds); after that the previous attempt is treated as dead and can be taken over |
| status_code | smallint | Nullable | HTTP status returned at the time |
| response | bytea | Nullable | Response body returned at the time, stored as the exact bytes the API layer sent, so replays are byte-identical (0001 used jsonb, which reorders keys and strips whitespace; 0002 changed it to bytea, see D37). Only successes and deterministic 4xx are stored; `REF_MOVED`, `IDEM_IN_PROGRESS`, `RATE_LIMITED` and 5xx are not |
| created_at | timestamptz | Not null | All writes are kept 14 days (same as draft expiry), then deleted by the daily cleanup job (see D1) |

Index: `(created_at)`, for cleanup. Flow in 7.7: the API layer first claims a row, and the core layer writes the final result in the same transaction as the business write (D21).

### audit_log: audit records with a hash chain

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| id | bigint | Primary key | Position on the chain, consecutive from 1; taken after locking `audit_chain_head`, not from an auto-increment sequence |
| at | timestamptz | Not null |  |
| principal, key_id, on_behalf_of, agent_session | text | principal not null | Who did it |
| action | text | Not null | `draft.create`, `draft.changes`, `draft.scope`, `draft.rebase`, `draft.resolve`, `draft.merge`, `draft.abandon`, `draft.restore`, `key.issue`, `key.revoke`, `repo.create`, `import.start`, `export.start`, `webhook.create`, `ref.freeze`, `policy.change`, `blob.purge`, `retention.prune`… |
| target | text | Not null | Object: `draft/d_…`, `main@1043`, `key/k_…`, `repo/hum`, `webhook/wh_…` |
| result | smallint | Not null | 1 success, 2 denied or failed (denied writes are recorded too, so permission probing can be found), 3 unchanged (the write was accepted but the content equals the current version, so no new version was produced, 7.14, D29) |
| error_code | text | Nullable | Error code when result is 2 |
| idem_key | text | Nullable | Idempotency-Key carried by the request |
| detail | jsonb | Nullable | Key parameters (no file content, no key plaintext) |
| prev_hash | bytea | Not null | Hash of the previous record (32 zero bytes for the first) |
| hash | bytea | Not null | sha256(prev_hash ‖ this record's canonical encoding). The encoding is called `hum-audit-v1` and is written like the changeset one: line by line "field value", null as `-`, detail via its sha256; the exact line layout is in the comments of `internal/core/admin.go` |

The three columns `on_behalf_of`, `error_code`, `idem_key` are ones the migration file has beyond the earlier 6.9 (D18).

`audit_chain_head` has exactly one row: `(id bigint, hash bytea)`, recording the chain head. When writing an audit record, the **last step** of the business transaction does `SELECT … FOR UPDATE` on this row, gets id and hash, inserts the new record, updates the head, and commits right away. So this row is locked for only about 1 ms before commit. The migration file pre-inserts the chain head (id 0, 32 zero bytes).

Why not auto-increment ids plus hashing in the background: the order in which auto-increment numbers are assigned differs from commit order (id 100 may commit before id 99), so background chaining would have to deal with "will this gap still be filled", which is far more complex than a single-row lock. When volume grows, split into multiple chains per day and per line, and write each chain's head hash into one summary record every day (later). `hum audit verify` recomputes from the start and reports the first id that does not match.

Division of labor with the changeset chain: the changeset chain proves "code history was not altered"; the audit chain proves "who did which admin action when was not altered" (issuing keys, freezing, changing policy, denied writes). Both chains must be verified.

### outbox, webhooks: pending events

One approach is three tables: pending events, push endpoints, and per-endpoint delivery progress (`webhook_deliveries`). hum delivers in subscription order and stops in place on failure to wait for a retry, so it only needs to record "which event we have pushed up to". The delivery progress therefore lives on the push endpoint row, and no separate `webhook_deliveries` is created (see D19).

| Table.field | Type | Constraint / default | Description |
|---|---|---|---|
| outbox.event_id | bigint | Primary key, auto-increment | Event cursor; both `GET /events` and webhooks follow it |
| outbox.type | text | Not null | `changeset.merged`, `draft.created`, `draft.revised`, `draft.conflict`, `draft.state_changed`, `draft.needs_review`, `pointer.moved`, `policy.changed`, `key.revoked`, `retention.pruned`… (full list in section 15; v0.1 emits the first five, see D20) |
| outbox.schema | smallint | Not null, default 1 | Payload format version |
| outbox.ref_id, seq, draft_id | — | Nullable | For filtering |
| outbox.prefixes | text[] | Not null, default empty | Top-level to second-level directories this event touches, for prefix subscriptions |
| outbox.paths | text[] | Nullable | All paths touched, used at delivery to filter by the subscriber key's permissions |
| outbox.actor | jsonb | Not null | Provenance, taken from the key: principal, key ID, session, runtime, model, ticket, labels |
| outbox.payload | jsonb | Not null | Event content, without file content or secrets (at most 200 paths; beyond that `files_truncated: true` with a link to look them up) |
| outbox.created_at | timestamptz | Not null | Kept 30 days after delivery |
| webhooks.hook_id | text | Primary key | `wh_` + ULID |
| webhooks.key_id | text | Not null | Key used at registration; events are filtered at delivery by the paths this key can read; if the key is revoked or expires, pushing pauses |
| webhooks.url, types, prefixes | text, text[], text[] | url not null; types, prefixes default empty | Where to push, which types and prefixes to subscribe to; empty = all types / all paths the key can read |
| webhooks.secret_enc | bytea | Not null | Signing secret, stored encrypted with the server master key `HUM_MASTER_KEY` (signing needs the original, so a hash alone will not do); the original is given only once at creation |
| webhooks.owner | text | Not null | Who created it |
| webhooks.state | smallint | Not null, default 1 | 1 active, 2 retrying, 3 paused |
| webhooks.cursor | bigint | Not null | Which event it has successfully pushed up to (advances only on 2xx); set to the latest event_id at creation, earlier events are not backfilled |
| webhooks.attempts, next_attempt_at, last_status, last_error | — | — | How many times the current event has been pushed, when to push next (exponential backoff, at most 10 minutes), last result |
| webhooks.created_at | timestamptz | Not null |  |

`outbox` is written in the same transaction as the business write, so "merged but event not sent" cannot happen. Each push endpoint is pushed in event ID order; if a push fails the cursor does not advance, and once the receiver recovers, delivery resumes from where it stopped (acceptance checklist item 16). Only one instance pushes to a given endpoint at a time (it holds the lease `webhook:<hook_id>`). The transaction also calls `pg_notify('hum_events', event_id)`, so instances push and refresh caches as soon as they are notified instead of waiting for a poll. `event_id` is an auto-increment column: two transactions might get 10 and 11 with 11 committing first, and a reader that sees 11 first would move its cursor past 10 and never push it. So a transaction that writes the outbox takes the same transaction-level advisory lock before getting an ID (the key is the ASCII of "humoutbx"); from taking the lock on, IDs are assigned one at a time and committed one at a time, so every ID below the visible one is already settled. This lock is taken last in the transaction (after the draft row lock and `audit_chain_head`; pgcore writes the outbox in one place before commit), so we never hold it while waiting for other row locks and deadlock. Signature header `Hum-Signature: t=<timestamp>,v1=<HMAC-SHA256>`; delivery details are in section 15.

## 6.8 Rules, repos and derived data

### merge_rules: per-path merge strategy

The source is `.hum/merge.yaml` at the top of each repo (versioned, changes need review; syntax in 7.5). The merge that changes this file recompiles the repo's rule rows in the same transaction. The `retention:` section in the same file is compiled into `retention_rules` (6.13); it and the merge strategy match independently and do not affect each other.

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| repo_id, ord | smallint, int | Composite primary key | Order in the file; earlier entries match first; with no match, three-way merge is used |
| pattern | text | Not null | Path pattern relative to the repo root, supports `*`, `**` |
| strategy | smallint | Not null | 1 line-based three-way merge (default), 2 append-only, 3 regenerate (no auto-merge, send back for regeneration; reserved in v0.1), 4 merge by JSON key (later), 5 syntax-tree merge (later), 6 no merge (conflict if both sides change; default for binaries) |
| options | jsonb | Nullable | E.g. which field to align JSON arrays on, what command regenerates |
| allow_auto_merge | boolean | Not null, default true | false = any auto-merge here sends it back to review (human-review and high-risk directories in section 14 set it to false). Always true in v0.1 |
| source_seq | bigint | Not null | Which version of merge.yaml it came from |

### acl_rules: directory permissions and confidentiality levels (section 13)

Fields: `rule_id, prefix, level, principal, perms, ai_read, deny, source_seq`, compiled from each repo's `.hum/policy.yaml`; syntax in 13.2. v0.1 does not create this table (D25); permissions only look at the key's `paths` and `ops`. Rules are always judged by the policy at the **current** version, even when reading historical versions (8.3).

### repos: repos

A repo is a top-level directory `/<name>/` in the namespace, registered in this table; every written path must fall under some registered repo, or `INVALID_PATH` is returned (see D2). Sections 5 and 12 call it a "mount"; it is the same thing, with no separate table.

| Field | Type | Constraint / default | Description |
|---|---|---|---|
| repo_id | smallint | Primary key |  |
| prefix | text | Not null, unique | `/hum/` (with trailing slash); v0.1 only allows a single top-level directory |
| name | text | Not null, unique |  |
| mode | smallint | Not null | 1 normal (hum is the source), 2 follow (during migration, the external git repo is the source and hum only imports and reconciles; reserved in v0.1), 3 frozen (reserved in v0.1) |
| remote_url | text | Nullable | Address of the source git repo for the last import (12.2) |
| default_branch | text | Nullable | Which branch was imported from remote_url |
| export_remote | text | Nullable | Which git remote export pushes to (e.g. a copy on GitHub); null = export without pushing |
| export_rule_version | smallint | Nullable | Export rule version frozen at the first export (12.4) |
| legacy_ref_id | smallint | Nullable | Which legacy history line holds the old history (refs.ref_id, named `legacy/<repo name>`) |
| cutover_seq | bigint | Nullable | At which main version hum became the source (the changeset of the imported snapshot, kind 3) |
| last_exported_seq, last_exported_sha | bigint, bytea | Nullable | How far export has got; the previous exported git commit ID is the parent of the next export |
| created_at | timestamptz | Not null |  |

The three columns `remote_url`, `default_branch`, `export_rule_version` are ones the migration file has beyond the earlier 6.9.

### git_map, git_commits, export_trees, bridge_jobs: git bridge

Details are in section 12; only the fields are listed here.

| Table | Fields | Description |
|---|---|---|
| git_map | Primary key `(repo_id, git_sha)`, `ref_id`, `seq`, `relation`; index `(ref_id, seq)` | git commit ID → changeset, kept forever so old links always resolve (12.2, `GET /resolve`). `relation`: 1 one-to-one, 2 side-branch commit brought in by this merge commit, 3 generated by export, 4 draft preview commit (reserved). Changesets skipped at export (they only changed paths with a retention policy that skips export, 12.11) get no row; to ask "which git commit corresponds to main@N", take the last relation-3 row with `seq <= N` (D31) |
| git_commits | Primary key `(repo_id, git_sha)`, `tree_sha`, `parents` (bytea[]), author and committer name, email, time, time zone (minutes), `message` (raw bytes), `extra_headers` (gpgsig, mergetag, etc. as-is) | Raw metadata of imported old commits, stored byte for byte, so any old commit can be rebuilt with the same commit ID (12.2) |
| export_trees | Primary key `(repo_id, dir_id)`, `tree_sha1`, `entries` | Exporter state (12.4): each directory's git tree hash as of `repos.last_exported_seq`; only directories on changed paths are recomputed; the repo's prefix directory is the root tree. With it, the exporter can continue on another instance without cloning |
| bridge_jobs | Primary key `job_id` (`j_` + ULID), `kind` (1 import, 2 export), `repo_id`, `state` (1 queued, 2 running, 3 succeeded, 4 failed), `params`, `progress`, `result`, `error_code`, `error`, `created_by`, `key_id`, several time columns; index `(state, created_at)` | Background jobs behind `POST /imports` and `POST /exports`. Import progress must survive process restarts and a wiped temp disk, so it is recorded in the database (D22). An import's `result` must include "number of tree hash mismatches", which must be 0 |

### snapshots, leases

| Table | Fields | Description |
|---|---|---|
| snapshots | `snapshot_id` primary key, `ref_id`, `seq`, `prefix`, `exclude_hash` (fingerprint of which directories were excluded), `max_level`, `object_key`, `size`, `file_count`, `manifest_sha256`, `created_at`; index `(ref_id, prefix, exclude_hash, max_level, seq DESC)` | Snapshot bundle registry (8.5); derived data, can be rebuilt if lost. Not created in v0.1 (D25) |
| leases | `name` primary key (job name, e.g. `webhook:<hook_id>`, `bridge:<job_id>`, `gc:idempotency`, `retention-prune`, later `green-advance`), `holder` (instance ID), `until`, `version` | With several humd instances, whoever holds the lease runs the background job; if a lease expires without renewal, another instance takes over |

## 6.9 Draft CREATE TABLE statements (migrations/0001)

Below is the end-state draft of the CREATE TABLE statements, which was also the starting point for agreeing on the schema on Saturday morning; the meaning of indexes and fields is in the tables above. Comments are in English (Chinese does not align in code blocks).

**For v0.1, `migrations/0001_init.sql` is authoritative.** That file has already been drafted following the proposals in `docs/DECISIONS.md`, and every column has a `COMMENT ON`. Differences from the draft below:

| Difference | What the migration file does | Basis |
|---|---|---|
| Tables not created in v0.1 | `pointers`, `approvals`, `attestations`, `acl_rules`, `snapshots`, `read_audit_hourly` (hourly read summaries, 13.6) are not created; they will be added in new migration files later | D25 |
| `webhook_deliveries` | Not created; delivery progress folded into `webhooks` | D19 |
| Extra tables | `git_map`, `git_commits`, `export_trees` (section 12) written in full; `bridge_jobs` (import/export jobs) added | D22 |
| Extra columns | `changesets.author_name/author_email`, `access_keys.author_name/author_email` (D8); `drafts.merged_unchanged` (D29); `audit_log.on_behalf_of/error_code/idem_key` (D18); `outbox.schema/paths/actor` (D19); `access_keys.revoked_by`; `repos.remote_url/default_branch/export_rule_version` (D22, 12.4) | See each item |
| Keys | `secret_hash` renamed to `secret_sha256` with a unique index; `grants`, `can_merge`, `can_act_for` replaced by `paths text[]` + `ops text[]`; key ID prefix `k_` | D4, D6 |
| Pre-inserted rows | Empty main line (ref_id 1), root directory `/`, audit chain head (id 0, 32 zero bytes) | 6.3, 6.4, 6.7 |

The draft below has already been updated to the migration file's column names and types; if the two still differ, the migration file wins. Columns kept for later (stacked drafts merging into the parent, forks, confidentiality levels, secret scanning, permanent deletion) are created in the migration file anyway, marked "reserved", and v0.1 code does not read them.

```sql
-- +goose Up
CREATE TABLE refs (
  ref_id        smallint PRIMARY KEY,
  name          text     NOT NULL UNIQUE,
  kind          smallint NOT NULL,              -- 1 main, 2 release, 3 legacy
  fork_ref_id   smallint,
  fork_seq      bigint,
  head_seq      bigint   NOT NULL DEFAULT 0,
  head_hash     bytea    NOT NULL,              -- 32 zero bytes when empty
  version       bigint   NOT NULL DEFAULT 0,    -- CAS counter
  frozen        boolean  NOT NULL DEFAULT false,
  frozen_reason text,
  created_at    timestamptz NOT NULL DEFAULT now()
);

-- pointers: not created in v0.1 (migrations/0001_init.sql); see DECISIONS D3, D25
CREATE TABLE pointers (
  name      text PRIMARY KEY,                   -- 'main-green', 'tag/v0.1'
  kind      smallint NOT NULL,                  -- 1 green (forward only), 2 tag (immutable)
  ref_id    smallint NOT NULL,
  seq       bigint   NOT NULL,
  version   bigint   NOT NULL DEFAULT 0,
  moved_by  text     NOT NULL,
  reason    jsonb,
  moved_at  timestamptz NOT NULL
);
CREATE INDEX pointers_target ON pointers (ref_id, seq);

CREATE TABLE changesets (
  ref_id            smallint NOT NULL,
  seq               bigint   NOT NULL,
  hash              bytea    NOT NULL UNIQUE,
  parent_hash       bytea    NOT NULL,
  kind              smallint NOT NULL,          -- 1 normal 2 revert 3 import 4 cherry-pick 5 purge
  message           text     NOT NULL,
  author            text     NOT NULL,
  author_name       text     NOT NULL,          -- display name snapshot for git export (DECISIONS D8)
  author_email      text     NOT NULL,          -- email snapshot for git export (DECISIONS D8)
  on_behalf_of      text,
  actor_kind        smallint NOT NULL,          -- 1 human 2 agent 3 service 4 import
  key_id            text,
  agent_session     text,
  agent_runtime     text,
  agent_model       text,
  ticket            text,
  labels            jsonb,
  draft_id          text,
  draft_rev         int,
  auto_merged_files int      NOT NULL DEFAULT 0,
  approvals         jsonb,
  file_count        int      NOT NULL,
  created_at        timestamptz NOT NULL,
  PRIMARY KEY (ref_id, seq)
);
CREATE INDEX cs_ticket  ON changesets (ticket) WHERE ticket IS NOT NULL;
CREATE INDEX cs_session ON changesets (agent_session) WHERE agent_session IS NOT NULL;

CREATE TABLE paths (
  path_id   bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  path      text     NOT NULL,                  -- NFC, absolute, no trailing slash
  is_dir    boolean  NOT NULL,
  parent_id bigint,
  name      text     NOT NULL,
  name_fold text     NOT NULL,                  -- NFC(casefold(NFC(name)))
  depth     smallint NOT NULL,
  UNIQUE (path, is_dir)
);
CREATE INDEX paths_parent ON paths (parent_id);
CREATE INDEX paths_prefix ON paths (path text_pattern_ops);

CREATE TABLE changeset_files (
  ref_id       smallint NOT NULL,
  seq          bigint   NOT NULL,
  path_id      bigint   NOT NULL,
  op           smallint NOT NULL,               -- 1 add 2 modify 3 delete 4 mode
  old_blob     bytea,
  new_blob     bytea,
  old_mode     smallint,
  new_mode     smallint,                        -- 1 normal 2 exec 3 symlink 4 gitlink
  merge_kind   smallint NOT NULL DEFAULT 0,     -- 0 as-is 1 diff3 2 append 3 json 4 ast
  renamed_from bigint,
  PRIMARY KEY (ref_id, seq, path_id)
);
CREATE INDEX cf_path_hist ON changeset_files (path_id, ref_id, seq DESC);

CREATE TABLE path_versions (
  ref_id    smallint NOT NULL,
  path_id   bigint   NOT NULL,
  from_seq  bigint   NOT NULL,
  to_seq    bigint,                             -- NULL = still live
  parent_id bigint   NOT NULL,
  name_fold text     NOT NULL,
  blob      bytea    NOT NULL,
  mode      smallint NOT NULL,
  size      bigint   NOT NULL,
  PRIMARY KEY (ref_id, path_id, from_seq)
);
CREATE INDEX pv_head_dir ON path_versions (ref_id, parent_id) WHERE to_seq IS NULL;
CREATE INDEX pv_dir_hist ON path_versions (ref_id, parent_id, from_seq);
CREATE UNIQUE INDEX pv_live_name ON path_versions (ref_id, parent_id, name_fold) WHERE to_seq IS NULL;
-- "is this blob still used by any version?"; needed by retention reclaim (v0.2) and GC (v0.3).
-- Created now because building it later on a large table is slow; cost to be checked in the load test.
CREATE INDEX pv_blob ON path_versions (blob);

CREATE TABLE dir_versions (
  ref_id        smallint NOT NULL,
  dir_id        bigint   NOT NULL,
  from_seq      bigint   NOT NULL,
  to_seq        bigint,
  parent_id     bigint   NOT NULL,
  name_fold     text     NOT NULL,
  live_children int      NOT NULL,
  PRIMARY KEY (ref_id, dir_id, from_seq)
);
CREATE INDEX dv_head_dir ON dir_versions (ref_id, parent_id) WHERE to_seq IS NULL;
CREATE INDEX dv_dir_hist ON dir_versions (ref_id, parent_id, from_seq);
CREATE UNIQUE INDEX dv_live_name ON dir_versions (ref_id, parent_id, name_fold) WHERE to_seq IS NULL;

CREATE TABLE blobs (
  sha256      bytea    NOT NULL,
  level       smallint NOT NULL,                -- 0 public 1 internal 2 restricted
  size        bigint   NOT NULL,
  stored_size bigint   NOT NULL,
  compression smallint NOT NULL,                -- 0 none 1 zstd
  git_sha1    bytea    NOT NULL,
  is_text     boolean  NOT NULL,
  line_count  int,
  scan_state  smallint NOT NULL DEFAULT 0,
  purged_at   timestamptz,
  reclaim_after timestamptz,                    -- set by the retention prune job (v0.2)
  reclaimed_at  timestamptz,                    -- object deleted because of retention, not purge
  created_at  timestamptz NOT NULL,
  PRIMARY KEY (sha256, level)
);
CREATE INDEX blobs_reclaim ON blobs (reclaim_after)
  WHERE reclaim_after IS NOT NULL AND reclaimed_at IS NULL;

CREATE TABLE uploads (
  upload_id    text PRIMARY KEY,
  draft_id     text     NOT NULL,
  key_id       text     NOT NULL,
  sha256       bytea    NOT NULL,
  size         bigint   NOT NULL,
  state        smallint NOT NULL,               -- 1 receiving 2 received 3 verified 4 attached 5 void
  staging_key  text     NOT NULL,
  multipart_id text,
  git_sha1     bytea,
  is_text      boolean,
  compression  smallint,
  stored_size  bigint,
  created_at   timestamptz NOT NULL,
  expires_at   timestamptz NOT NULL
);
CREATE INDEX uploads_draft ON uploads (draft_id, sha256);
CREATE INDEX uploads_gc    ON uploads (state, expires_at);

CREATE TABLE drafts (
  draft_id         text PRIMARY KEY,
  ref_id           smallint NOT NULL,
  base_seq         bigint   NOT NULL,
  base_from        smallint NOT NULL,           -- 1 main head 2 green 3 explicit
  stacked_on       text,
  stacked_on_rev   int,
  target_kind      smallint NOT NULL DEFAULT 1, -- 1 into ref, 2 into parent draft
  forked_from      text,
  forked_from_rev  int,
  rev              int      NOT NULL DEFAULT 0,
  state            smallint NOT NULL,           -- see 7.1
  review_requested boolean  NOT NULL DEFAULT false,
  title            text,
  owner            text     NOT NULL,
  key_id           text     NOT NULL,
  agent_session    text,
  agent_runtime    text,
  agent_model      text,
  ticket           text,
  kind             smallint NOT NULL DEFAULT 1, -- 1 normal 2 direct-commit temp
  last_active_at   timestamptz NOT NULL,
  expires_at       timestamptz NOT NULL,
  merged_seq       bigint,
  merged_unchanged boolean  NOT NULL DEFAULT false, -- merged without a changeset (7.14, DECISIONS D29)
  closed_at        timestamptz,
  created_at       timestamptz NOT NULL,
  updated_at       timestamptz NOT NULL
);
CREATE INDEX drafts_stacked ON drafts (stacked_on) WHERE stacked_on IS NOT NULL;
CREATE INDEX drafts_expiry  ON drafts (state, expires_at);
CREATE INDEX drafts_session ON drafts (agent_session);
CREATE INDEX drafts_owner   ON drafts (owner, state);

CREATE TABLE draft_scopes (
  draft_id text NOT NULL,
  prefix   text NOT NULL,                       -- ends with '/' for a directory
  PRIMARY KEY (draft_id, prefix)
);
CREATE INDEX draft_scopes_prefix ON draft_scopes (prefix text_pattern_ops);

CREATE TABLE draft_files (
  draft_id  text   NOT NULL,
  path_id   bigint NOT NULL,
  base_blob bytea,
  base_mode smallint,
  new_blob  bytea,                              -- NULL = delete
  new_mode  smallint,
  rev       int    NOT NULL,
  PRIMARY KEY (draft_id, path_id)
);
CREATE INDEX df_path ON draft_files (path_id);

CREATE TABLE draft_revisions (
  draft_id      text     NOT NULL,
  rev           int      NOT NULL,
  kind          smallint NOT NULL,              -- 1 changes 2 rebase 3 resolve 4 fold 5 follow-stack 6 fork
  author        text     NOT NULL,
  key_id        text,
  agent_session text,
  base_seq      bigint   NOT NULL,
  message       text,
  idem_key      text,
  created_at    timestamptz NOT NULL,
  PRIMARY KEY (draft_id, rev)
);

CREATE TABLE draft_file_revs (
  draft_id  text   NOT NULL,
  rev       int    NOT NULL,
  path_id   bigint NOT NULL,
  base_blob bytea,
  base_mode smallint,
  new_blob  bytea,
  new_mode  smallint,
  PRIMARY KEY (draft_id, path_id, rev)
);

CREATE TABLE draft_conflicts (
  draft_id    text     NOT NULL,
  path_id     bigint   NOT NULL,
  rev         int      NOT NULL,
  kind        smallint NOT NULL,
  against     text     NOT NULL,                -- 'main@1042' or 'draft/d_x@r5'
  base_blob   bytea,
  target_blob bytea,
  draft_blob  bytea,
  detail      jsonb,
  created_at  timestamptz NOT NULL,
  PRIMARY KEY (draft_id, path_id)
);

-- approvals, attestations: not created in v0.1; see DECISIONS D25
CREATE TABLE approvals (
  approval_id   text PRIMARY KEY,
  draft_id      text     NOT NULL,
  rev           int      NOT NULL,
  reviewer      text     NOT NULL,
  key_id        text     NOT NULL,
  reviewer_kind smallint NOT NULL,              -- 1 human 2 agent
  decision      smallint NOT NULL,              -- 1 approve 2 request changes
  files         jsonb    NOT NULL,              -- {path: "sha256:..."}
  comment       text,
  created_at    timestamptz NOT NULL
);
CREATE INDEX approvals_draft ON approvals (draft_id);

CREATE TABLE attestations (
  attestation_id text PRIMARY KEY,
  subject_kind   smallint NOT NULL,             -- 1 draft rev 2 ref version 3 merge result
  draft_id       text,
  draft_rev      int,
  ref_id         smallint NOT NULL,
  base_seq       bigint   NOT NULL,
  check_name     text     NOT NULL,
  watch_prefixes text[]   NOT NULL,
  status         smallint NOT NULL,             -- 1 pass 2 fail 3 error 4 skipped
  view_hash      bytea,
  reporter       text     NOT NULL,
  key_id         text     NOT NULL,
  self_reported  boolean  NOT NULL,
  url            text,
  summary        text,
  created_at     timestamptz NOT NULL
);
CREATE INDEX att_draft ON attestations (draft_id, draft_rev);
CREATE INDEX att_ref   ON attestations (check_name, ref_id, base_seq) WHERE subject_kind = 2;

CREATE TABLE access_keys (
  key_id         text PRIMARY KEY,              -- 'k_' + ULID (DECISIONS D4)
  secret_sha256  bytea    NOT NULL UNIQUE,      -- sha256 of the full plaintext 'hum_' + 43 base64url chars
  name           text,
  principal      text     NOT NULL,
  author_name    text     NOT NULL,             -- DECISIONS D8
  author_email   text     NOT NULL,
  kind           smallint NOT NULL,             -- 1 user 2 service 3 session 4 build (read-only)
  paths          text[]   NOT NULL,             -- {'/hum/docs/'}; '/' = everything (DECISIONS D6)
  ops            text[]   NOT NULL,             -- read write merge admin issue; review attest act_for reserved
  max_level      smallint NOT NULL DEFAULT 1,
  parent_key_id  text,
  issued_by      text     NOT NULL,
  agent_session  text,
  agent_runtime  text,
  agent_model    text,
  ticket         text,
  labels         jsonb,
  expires_at     timestamptz,
  revoked_at     timestamptz,
  revoked_by     text,
  revoked_reason text,
  last_used_at   timestamptz,
  created_at     timestamptz NOT NULL
);
CREATE INDEX keys_principal ON access_keys (principal);
CREATE INDEX keys_parent    ON access_keys (parent_key_id);
CREATE INDEX keys_session   ON access_keys (agent_session);
CREATE INDEX keys_expiry    ON access_keys (expires_at) WHERE revoked_at IS NULL;

CREATE TABLE idempotency_keys (
  scope_hash     bytea PRIMARY KEY,             -- sha256(principal \n method \n route \n key)
  principal      text     NOT NULL,
  method         text     NOT NULL,
  route          text     NOT NULL,
  idem_key       text     NOT NULL,
  request_sha256 bytea    NOT NULL,
  state          smallint NOT NULL,             -- 1 in progress 2 done
  locked_until   timestamptz,
  status_code    smallint,
  response       bytea,                         -- body bytes as sent; jsonb in 0001, bytea since 0002 (D37)
  created_at     timestamptz NOT NULL
);
CREATE INDEX idem_gc ON idempotency_keys (created_at);

CREATE TABLE audit_log (
  id            bigint PRIMARY KEY,
  at            timestamptz NOT NULL,
  principal     text     NOT NULL,
  key_id        text,
  on_behalf_of  text,                           -- DECISIONS D18
  agent_session text,
  action        text     NOT NULL,
  target        text     NOT NULL,
  result        smallint NOT NULL,              -- 1 ok 2 denied/failed 3 unchanged (7.14)
  error_code    text,                           -- error code when result = 2
  idem_key      text,
  detail        jsonb,
  prev_hash     bytea    NOT NULL,
  hash          bytea    NOT NULL
);
CREATE TABLE audit_chain_head (
  one  boolean PRIMARY KEY DEFAULT true CHECK (one),
  id   bigint NOT NULL,
  hash bytea  NOT NULL
);

CREATE TABLE outbox (
  event_id   bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  type       text   NOT NULL,
  schema     smallint NOT NULL DEFAULT 1,       -- payload format version
  ref_id     smallint,
  seq        bigint,
  draft_id   text,
  prefixes   text[] NOT NULL DEFAULT '{}',
  paths      text[],                            -- all touched paths, for permission filtering
  actor      jsonb  NOT NULL,                   -- provenance from the key
  payload    jsonb  NOT NULL,
  created_at timestamptz NOT NULL
);
CREATE INDEX outbox_gc ON outbox (created_at);
-- webhooks carries its own delivery cursor; no webhook_deliveries table (DECISIONS D19)
CREATE TABLE webhooks (
  hook_id         text PRIMARY KEY,
  key_id          text    NOT NULL,             -- events are filtered by this key's paths
  url             text    NOT NULL,
  types           text[]  NOT NULL DEFAULT '{}',-- empty = all types
  prefixes        text[]  NOT NULL DEFAULT '{}',-- empty = all the key can read
  secret_enc      bytea   NOT NULL,             -- encrypted with HUM_MASTER_KEY
  owner           text    NOT NULL,
  state           smallint NOT NULL DEFAULT 1,  -- 1 active 2 retrying 3 paused
  cursor          bigint  NOT NULL,             -- last event_id acknowledged with 2xx
  attempts        int     NOT NULL DEFAULT 0,
  next_attempt_at timestamptz,
  last_status     int,
  last_error      text,
  created_at      timestamptz NOT NULL
);

CREATE TABLE merge_rules (
  repo_id          smallint NOT NULL,
  ord              int      NOT NULL,
  pattern          text     NOT NULL,
  strategy         smallint NOT NULL,           -- 1 diff3 2 append 3 regenerate 4 json 5 ast 6 none
  options          jsonb,
  allow_auto_merge boolean  NOT NULL DEFAULT true,
  source_seq       bigint   NOT NULL,
  PRIMARY KEY (repo_id, ord)
);

-- retention: keep only recent versions of some paths (6.13)
CREATE TABLE retention_rule_sets (
  repo_id    smallint NOT NULL,
  source_seq bigint   NOT NULL,                 -- main seq whose .hum/merge.yaml produced this set
  rule_count int      NOT NULL,                 -- 0 = retention section removed from that seq on
  created_at timestamptz NOT NULL,
  PRIMARY KEY (repo_id, source_seq)
);
CREATE TABLE retention_rules (
  repo_id       smallint NOT NULL,
  source_seq    bigint   NOT NULL,              -- old sets are kept: export and prune ask "rules at seq N"
  ord           int      NOT NULL,              -- first match wins
  pattern       text     NOT NULL,              -- relative to repo root, supports * and **
  keep_versions int,                            -- NULL = no limit by count
  keep_days     int,                            -- NULL = no limit by age; at least one is set
  export_mode   smallint NOT NULL DEFAULT 1,    -- 1 skip in git export (only value for now)
  PRIMARY KEY (repo_id, source_seq, ord),
  CHECK (keep_versions IS NOT NULL OR keep_days IS NOT NULL),
  CHECK (keep_versions IS NULL OR keep_versions >= 1),
  CHECK (keep_days IS NULL OR keep_days >= 1)
);
CREATE TABLE pruned_ranges (
  ref_id          smallint NOT NULL,
  path_id         bigint   NOT NULL,
  from_seq        bigint   NOT NULL,
  to_seq          bigint   NOT NULL,            -- exclusive; the file existed during the whole range
  parent_id       bigint   NOT NULL,            -- for listing old versions of a directory
  name_fold       text     NOT NULL,
  change_count    int      NOT NULL,            -- how many versions were dropped (the "K changes")
  first_at        timestamptz NOT NULL,         -- time of the changeset at from_seq
  last_at         timestamptz NOT NULL,         -- time of the last dropped version
  reclaimed_bytes bigint   NOT NULL DEFAULT 0,  -- size of the dropped versions (before dedup)
  rule_set_seq    bigint   NOT NULL,            -- retention_rule_sets.source_seq that allowed it
  pruned_at       timestamptz NOT NULL,
  PRIMARY KEY (ref_id, path_id, from_seq)
);
CREATE INDEX pr_dir ON pruned_ranges (ref_id, parent_id, from_seq);
CREATE TABLE retention_progress (
  repo_id       smallint PRIMARY KEY,
  last_seq      bigint NOT NULL DEFAULT 0,      -- changesets up to here already looked at
  last_sweep_at timestamptz                     -- last full sweep for keep_days rules
);

CREATE TABLE repos (
  repo_id           smallint PRIMARY KEY,
  prefix            text     NOT NULL UNIQUE,
  name              text     NOT NULL UNIQUE,
  mode              smallint NOT NULL,          -- 1 normal 2 follow (migration) 3 frozen
  remote_url        text,                       -- source of the last import (12.2)
  default_branch    text,
  export_remote     text,
  export_rule_version smallint,                 -- frozen at the first export (12.4)
  legacy_ref_id     smallint,
  cutover_seq       bigint,
  last_exported_seq bigint,
  last_exported_sha bytea,
  created_at        timestamptz NOT NULL
);

CREATE TABLE leases (
  name    text PRIMARY KEY,
  holder  text   NOT NULL,
  until   timestamptz NOT NULL,
  version bigint NOT NULL DEFAULT 0
);
-- git_map, git_commits, export_trees, bridge_jobs: in migrations/0001_init.sql (section 12, 6.8)
-- snapshots, acl_rules: later migrations (8.5, 13)
-- seed rows: main (ref_id 1, empty), root path '/', audit chain head (id 0, 32 zero bytes)
-- v0.1 note: pruned_ranges and retention_progress stay empty until the prune job ships in v0.2
```

## 6.10 Common queries

They are written as SQL to make clear "which index, how many lookups"; Go code is generated from them with sqlc. `$N` are all parameters.

| Task | Query | Index used, cost |
|---|---|---|
| Read one file at main@N | Q1 below: take one row with `from_seq <= N` in descending order, then check whether `to_seq` is greater than N | Descending primary key scan, reads only one row. An earlier version only said "from_seq ≤ N and to_seq is null or greater than N", without ordering or a single row; a review comment pointed out it would scan more, so it was changed to this |
| Read a batch of files | Batch version of Q1: `path_id = ANY($ids)` with `DISTINCT ON (path_id)` | One query for the batch |
| List a directory at the latest main | Q2: files from `path_versions`, subdirectories from `dir_versions`, both using the "currently live" partial index; the two result sets are combined and sorted by name | Two index queries, proportional to directory size |
| List a directory at main@N | Q3: take rows with `from_seq <= N` from `pv_dir_hist`, then filter on `to_seq` | Scans every row in this directory's history. Very old versions of hot, large directories are slow; this is the cost accepted in 6.11 |
| Last 50 changes of a file | Q4 | `cf_path_hist` |
| Who touched these paths in a version range | Q5: used by merge retries and draft sync | `cf_path_hist`, one point lookup per path |
| Read one file in a draft's view | Check `draft_files` first; if absent, look at `stacked_on` and recursively check that draft; if still absent, read `main@base_seq` with Q1 | One extra point lookup per stacking level (the number of levels is capped, see 7.6) |
| Read revision r of a draft | Q6: for each path, the last row with `rev <= r` | `draft_file_revs` primary key |
| Active drafts on a path (active-change hint) | Q7: two parts, one for "drafts that changed these files", one for "drafts whose declared scope covers these paths or lies inside my scope" | `df_path` and `draft_scopes_prefix` |
| Read one file on a release line | First look it up on the release line with Q1 (a release line stores only changes after the fork); if absent and not deleted, look it up on the parent line with Q1 at `fork_seq` | Two point lookups, both indexed. A review comment said "layered queries defeat the index"; that overstates it. Listing a directory merges two result sets (later) |

```
-- Q1: one file at main@N
SELECT blob, mode, size, to_seq
  FROM path_versions
 WHERE ref_id = $main AND path_id = $p AND from_seq <= $N
 ORDER BY from_seq DESC
 LIMIT 1;
-- exists iff a row came back AND (to_seq IS NULL OR to_seq > $N)

-- Q1 batch
SELECT DISTINCT ON (path_id) path_id, blob, mode, size, to_seq
  FROM path_versions
 WHERE ref_id = $main AND path_id = ANY($ids) AND from_seq <= $N
 ORDER BY path_id, from_seq DESC;

-- Q2: list a directory at main head (files, then subdirectories)
SELECT p.name, v.blob, v.mode, v.size
  FROM path_versions v JOIN paths p USING (path_id)
 WHERE v.ref_id = $main AND v.parent_id = $dir AND v.to_seq IS NULL;
SELECT p.name
  FROM dir_versions d JOIN paths p ON p.path_id = d.dir_id
 WHERE d.ref_id = $main AND d.parent_id = $dir AND d.to_seq IS NULL;

-- Q3: list a directory at main@N
SELECT p.name, v.blob, v.mode, v.size
  FROM path_versions v JOIN paths p USING (path_id)
 WHERE v.ref_id = $main AND v.parent_id = $dir
   AND v.from_seq <= $N AND (v.to_seq IS NULL OR v.to_seq > $N);

-- Q4: last 50 changes of a file
SELECT f.seq, f.op, f.old_blob, f.new_blob, c.author, c.agent_session, c.ticket, c.created_at
  FROM changeset_files f JOIN changesets c USING (ref_id, seq)
 WHERE f.path_id = $p AND f.ref_id = $main
 ORDER BY f.seq DESC
 LIMIT 50;

-- Q5: did anything in (h, h2] touch these paths?
SELECT DISTINCT path_id
  FROM changeset_files
 WHERE ref_id = $main AND seq > $h AND seq <= $h2 AND path_id = ANY($paths);

-- Q6: draft d at revision r
SELECT DISTINCT ON (path_id) path_id, base_blob, new_blob, new_mode
  FROM draft_file_revs
 WHERE draft_id = $d AND rev <= $r
 ORDER BY path_id, rev DESC;

-- Q7a: active drafts that modified these files
SELECT f.path_id, d.draft_id, d.title, d.owner, d.agent_session, d.ticket, d.last_active_at
  FROM draft_files f JOIN drafts d USING (draft_id)
 WHERE f.path_id = ANY($paths)
   AND d.state IN (1, 2, 3, 4)
   AND d.draft_id <> $me
   AND d.last_active_at > now() - $hint_ttl;

-- Q7b: active drafts whose declared scope covers or lies under what I asked for
--   $ancestors = every ancestor prefix of every asked path, e.g. '/hum/', '/hum/internal/', ...
--   $asked     = one asked prefix; escape % and _ before LIKE
SELECT s.prefix, d.draft_id, d.title, d.owner, d.agent_session, d.ticket, d.last_active_at
  FROM draft_scopes s JOIN drafts d USING (draft_id)
 WHERE (s.prefix = ANY($ancestors) OR s.prefix LIKE $asked || '%')
   AND d.state IN (1, 2, 3, 4)
   AND d.draft_id <> $me
   AND d.last_active_at > now() - $hint_ttl;
```

## 6.11 Why an interval table instead of git-style trees

### The git way

Every commit rewrites every directory object on the changed path. The more entries a directory holds flat, the bigger each rewritten listing. An example: in a knowledge-base repo, one directory holds thousands of requirement directories flat; changing one file in any requirement rewrites that whole listing of thousands of entries. With enough commits, these directory objects alone can pile up to several GiB in history.

### The interval table way

Record only "which file changed": changing a file closes one old interval and opens a new one. Write volume depends only on how many files changed, not on directory size. Querying history by path is naturally fast (one index).

| Cost and trade-off | Description |
|---|---|
| Cost 1 | There is no ready-made "hash of the whole version". At git export the exporter computes it per directory (`export_trees` keeps each directory's last computed tree hash, and only the few changed paths are recomputed). |
| Cost 2 | Listing a large directory at a very old version scans every interval in that directory's history, which is slower than reading one directory object. |
| Why it is acceptable | Reading a whole directory at an old version is rare (revert and bisect use snapshot bundles); the whole-version hash has to be computed at export anyway. If it does get slow, add "directory checkpoints": store a listing of large directories every so many versions, and fill in old reads from the nearest checkpoint (later). |
| Directory rename | Renaming a directory with 2,000 files closes 2,000 intervals and opens 2,000 new ones, 4,000 rows in total, one transaction's work; in git, 2,000 files change too. A review comment worried about "write amplification on directory rename"; it is not a problem. |

## 6.12 Growth and partitioning

| Table | Growth (estimated for a write-heavy deployment) | When and how to partition |
|---|---|---|
| changeset_files, path_versions | Each grows about "merges per day × average files per merge × 365" rows a year; with tens of thousands of merges a day and a few files each, that is tens of millions of rows a year | No partitioning below 500 million rows per table. Beyond that, hash-partition `path_versions` by path_id (all queries carry path_id or parent_id, so a single-file query touches one partition after hash partitioning), and range-partition `changeset_files` by seq |
| Imported old history | Old commits × average files per commit, usually far less than a year of mainline growth | Negligible |
| audit_log | Same order as write requests | Partition monthly (not in v0.1). Partitioning does not affect the hash chain, which follows id |
| Read records | Read requests usually far outnumber writes; if every one went into PG at peak, it would quickly be the largest table | Not in PG: details are written hourly as compressed files to object storage, and PG stores only hourly summaries (section 13) |
| Paths configured with "keep only the latest few versions" | Changesets, `changeset_files` and audit records still get one row per write, which adds up; `path_versions` keeps only the latest few versions per path plus one or two rows in `pruned_ranges` | Change log volume is the same as without a policy; the savings are historical interval rows and old content in object storage (6.13). Whether to compress the change log itself too: see "Approaches not taken" at the end of 6.13. Writes that do not change content never produce a version anyway (7.14) |
| outbox, idempotency_keys, uploads | Same order as write requests, but with retention periods | Delete expired rows daily; when large, partition by day and drop whole partitions |
| The refs row | Updated on every merge; PG leaves old row versions behind waiting for vacuum (vacuum: PG's background cleanup of old row versions) | Not a volume problem but a "vacuum gets stuck" problem: any long transaction in the same database keeps this row's old versions from being cleaned, and things get slower and slower. So a dedicated instance is recommended for hum's database; when sharing, every account must set an idle-in-transaction timeout (`idle_in_transaction_session_timeout`) and vacuum lag must be monitored (7.11, section 16) |

## 6.13 Retention: keep only the latest few versions

This is a general hum capability: configure "keep only the latest few versions" for some paths, and a background job reclaims the content of older versions, leaving only a "K changes happened here" record. It fits copies whose **originals exist elsewhere, can be regenerated at any time, whose old versions nobody looks at, but which agents must still read as files**. This section covers its config, data model, prune job and effects elsewhere. **All of it is a proposal**, to be reviewed together when the schema is agreed on Saturday morning.

It started with multi-writer knowledge-base repos: most commits in these repos come from background programs, and many are copies of originals that exist elsewhere, whose old versions only cost money. Section 15.11 proposes that adopters first sort background-written data into three groups: copies of originals that exist elsewhere (snapshots of external docs, owners and scopes synced from other systems, docs generated from config) go into the adopter's own database, and only those agents must read as files go into hum with "keep only the latest 1 version"; discussion digests, timelines and meeting notes are knowledge in themselves and stay in hum with full history; registration records (such as material registries) go into the adopter's own database (proposal, pending adopter confirmation, see D34 in docs/DECISIONS.md). Under this split, retention at one adopter only covers the part of the first group that must be files; it is mainly a general capability for every deployment.

### What fits

File copies whose originals exist elsewhere and can be regenerated: snapshots scraped from a docs platform, docs generated from config tables, synced owner lists. Keeping old versions only costs money; to see history, look at the original.

### What does not fit

Content whose history is the content: discussion digests, timelines, meeting notes, docs people write, signed-off review versions; keep these in full. Registration records that need field queries are a table at heart and belong in a database rather than files; hum does not query them on their behalf.

### Why history is not rewritten

git's way is to rewrite history: every commit ID changes and every copy has to be redone. hum does not change the change log: changesets and each file's before and after hashes stay, and the hash chain can still be verified; only content and old interval rows are reclaimed.

### Where the config goes: in the same file as merge strategies

It goes in `.hum/merge.yaml` at the top of each repo, as a `retention:` section next to the per-path merge strategies (`rules:`, 7.5). Each section is read top to bottom and the first match wins; they do not affect each other: one path can be merged "append-only" and stored "keep only the latest few versions" at the same time. Paths with no match keep everything (default). (Proposal)

```yaml
# /kb/.hum/merge.yaml   (example knowledge-base repo; paths are made up)
rules:
  - paths: ["**/timeline.md", "**/chat-digest.md"]
    strategy: append            # bots only add lines at the end
  - paths: ["**/*"]
    strategy: text

retention:
  - paths: ["topics/*/state/**"]
    keep_versions: 20           # keep the latest 20 versions of each file
    keep_days: 7                # and every version replaced in the last 7 days
  - paths: ["topics/*/owners.json"]
    keep_versions: 5
  # export: skip               # the default and, for now, the only choice (see 12.11)
  # not listed = keep every version
```

| Field | Meaning | Notes |
|---|---|---|
| paths | Path patterns relative to the repo root, supports `*`, `**` | Same syntax as merge strategies |
| keep_versions | Keep the latest N versions of each file (the current version counts) | At least 1; no default. At least one of this and `keep_days` must be given; if only one is given, the other means "no limit by it" (see D27) |
| keep_days | Keep every version replaced in the last N days | At least 1. If both are given, the wider one wins: a version is kept if it meets either |
| export | How to handle it when exporting to git | Only `skip` (do not export) for now, which is also the default; reasons in 12.11 and D28; the field is kept for later |

- **Verified at merge**: if it is wrong (neither given, a number less than 1, a malformed pattern), the merge is rejected with 400 `INVALID_ARGUMENT`, and `details` points to the line.
- **Changes need human approval**: lowering retention or adding a policy to new paths causes old content to be reclaimed irrecoverably, so changes to the `retention:` section are treated as `human_only` (only human approval counts) (section 14). v0.1 has no review: at merge, the compiled `retention:` section in the draft is compared with mainline's; if they differ, the key must have the `admin` op, otherwise 403 `OP_FORBIDDEN` (`need: admin`) is returned; changing only the `rules:` section is unaffected (see D30). (Proposal)
- **When it takes effect**: the merge that changes this file compiles the new rules into `retention_rules` in the same transaction, and records a row in `retention_rule_sets`: "this set applies from seq N". Old rule sets are not deleted: export and prune both ask "which rule set applied at seq N", and take the latest set with `source_seq <= N` (12.11 and prune step 2 below).
- **Widening does not bring things back**: changing `keep_versions` from 5 to 50 does not recover already reclaimed content; it only means less is reclaimed from then on.

### Data model

| Thing | Still there after prune? | Why |
|---|---|---|
| Changesets `changesets` | Yes, every row | The hash chain must be verifiable from start to end; "who changed it when" is also needed for audit |
| Which files each changeset changed `changeset_files` | Yes, every row | It holds only path IDs and before/after content hashes, no content; the changeset hash is computed from these rows (6.3), so deleting them would make the chain unverifiable |
| Interval table `path_versions` | Rows for the pruned versions are **deleted** and replaced by one row in `pruned_ranges` | Interval rows are what "read a file at a version" looks up; keeping them pointing to deleted content is pointless and also slows down listing old directories |
| Pruned ranges `pruned_ranges` | New, usually one or two rows per path | Records "this file existed throughout [from_seq, to_seq), had K changes, content reclaimed"; when the next prune continues from the end of the previous range, it moves this row's `to_seq` forward and adds to K instead of starting a new row |
| Content `blobs` and object storage | Content no longer used anywhere else has its object deleted after a grace period; the `blobs` row stays, with `reclaimed_at` filled in | The same content may be used by other paths or other drafts (content is deduplicated), so it cannot be deleted directly; references must be checked first |
| Audit records `audit_log` | Yes. Every write is recorded as usual; the prune job adds one `retention.prune` record per batch | Audit records prove "who did what", regardless of whether content is kept; one row per write, so volume depends on how often paths with a policy are written |

`pruned_ranges` only holds contiguous spans in which "the file existed throughout": if it was deleted and added back in between, that becomes two spans, so listing an old directory can say exactly "was this file here at that time". Fields are in the CREATE TABLE statements in 6.9.

### How the prune job runs (v0.2)

A background job holding the lease `retention-prune` (`leases` in 6.8), so only one runs when there are several instances. Step by step:

1. **Find candidate paths**. Two sources: (1) incremental: read `changeset_files` from `retention_progress.last_seq` onward; paths that changed and matched some retention rule at the time become candidates (they have one more old version); (2) a full sweep once a day: paths configured with only `keep_days` have old versions expire over time even without new changes, so sweep the rows with a closed interval by repo prefix.
2. **Decide per path "what to keep"**. Read all of this path's interval rows on mainline (descending `from_seq`, via the primary key). A row is kept if any of these holds:
   - It is the latest row (whether live or not);
   - It is among the latest `keep_versions` rows;
   - It was replaced (the merge time of the changeset at `to_seq`) within the latest `keep_days` days;
   - It was replaced less than a minimum retention age ago (deployment config `HUM_RETENTION_MIN_AGE`, proposed initial value 24 hours): this gives followers, event subscribers and the exporter time to read it;
   - It covers a "protected version": the base version of a still-open draft, a version pointed to by the green line or a tag, or the version of an unexpired snapshot bundle;
   - Some version in its span is one where this path was **not** under a retention policy (judged by the rule set at the time): those versions were exported to git as ordinary files, and re-exporting will need the content (12.11);
   - Its repo is still within the migration rollback window (section 12; how long is set by the deployer at migration): a rollback must push the full content of that period back to the original platform.

   Everything else is to be pruned, merged into spans "end to end".
3. **One transaction per batch** (proposal: 500 paths per batch): delete these interval rows; write a new row in `pruned_ranges`, or extend the immediately preceding span; for the content hashes referenced by the deleted rows, set `reclaim_after = now() + grace period` in `blobs` (proposal: 7 days, same as general garbage collection); write an audit record `retention.prune` (which repo, which rule set, how many paths, how many rows, sha256 of this batch's range list); write a pending event `retention.pruned` (prefixes involved, version range, counts), on which each instance drops its cache of old versions for these paths; update `retention_progress`.
4. **Delete content** (second phase of the same job): take content whose `reclaim_after` has passed and that is not yet reclaimed, and check references once more: are there still rows in `path_versions` using it (via the `pv_blob` index; any line, any path counts); do drafts' `draft_files`, `draft_file_revs`, `draft_conflicts` or upload staging still use it. If nothing does, delete the object under the corresponding level in object storage and fill in `reclaimed_at`; otherwise clear `reclaim_after` and do not delete.

Some notes:

- Crashing midway is fine: each batch is one transaction; deleting objects happens outside the transaction, checking references before deleting; if it crashes halfway, the next run redoes it, and deleting an already deleted object again is harmless.
- Why interval rows are deleted at once but content waits for a grace period: once interval rows are gone, readers immediately get a clear 410; deleting content a few days later leaves room for read requests and caches "already in flight", and gives a rescue window for misconfigured rules (within the grace period an admin can reattach the content; exactly how is to be confirmed).
- Checking references requires looking up the interval table by content hash, so 6.9 adds the `pv_blob` index to `path_versions`; general garbage collection (v0.3) also uses it. It is one more index on the largest table, so its cost must be checked in the load test (acceptance checklist items 19 and 20; if the load test shows a clear slowdown, the index can be dropped for now and created before the prune job ships, see D32). "Keep a reference count on `blobs`" was not chosen: every merge would have to update several more count rows, and common content (such as the empty file) would become a single row everyone fights over.

### Effects elsewhere

| Where | Effect | Details |
|---|---|---|
| Merge algorithm | **No effect**. Merge needs three pieces of content: the version at mainline head (the latest version is always kept), the base content recorded by the draft (referenced by the draft, so prune step 4 will not delete it), and the new content in the draft. Merge strategies, name collision checks and compare-and-swap are unchanged. The merge that changes `.hum/merge.yaml` recompiles retention rules along the way, in the same step as recompiling merge rules | 7.4, 7.13 |
| Reads | Reading a pruned version returns 410 `VERSION_PRUNED`, with the earliest version of this path that can still be read; listing an old directory still lists such files, marked "content reclaimed"; consecutive pruned changes are merged into one entry in history | 8.6, 9.7 |
| "Results for a fixed version never change" | For such paths this holds only within the retention period: after expiry, the same `main@N` read goes from content to 410. Other paths are unaffected | 8.2 |
| Export to git | Such paths are not exported by default; so exported commit IDs are independent of prune and stay the same every time (D28) | 12.11 |
| Audit, permanent deletion | Audit records and the hash chain are unaffected; permanent deletion works as usual and is a separate thing from prune (reading permanently deleted content returns 410 `PURGED`) | 13.9, 13.11 |
| Legacy history lines | Imported legacy history lines `legacy/…` are not pruned by default: imported commit IDs must export exactly as they were and match the original platform's archive. Whether to enable it for legacy history lines too is decided when the prune job is built in v0.2 (D32) | 12.2 |
| Backups | Daily logical backups export the change log as usual; pruned content is in no backup, which is the very point of configuring this policy | Section 16 |

### Approaches not taken

- **Also delete `changeset_files` and keep only one summary**: this would save some more rows, but the changeset hash is computed from these rows, so deleting them makes the hash chain unverifiable. Doing it would require changing the canonical encoding to "a hash of the file list", which would have to be decided before v0.1 fixes the encoding. These rows hold only hashes and are small, so this is not done, and the `hum-changeset-v1` encoding stays (see D33).
- **Keep only the content of the latest few versions, but keep all interval rows**: reading an old version would first find the interval row and only then discover the content is gone, one step slower, and listing old directories would not get faster either.
- **Fix it by version count only, with no support for days**: some copies change hundreds of times a day, so keeping 20 versions covers only a few minutes; a day-based limit guarantees "yesterday's state can still be seen".

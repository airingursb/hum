-- hum v0.1 initial schema (goose migration 0001).
--
-- Target: PostgreSQL 15+. One deployment = one namespace (no tenant column, 6.2).
-- Base draft: plan section 6.9, reconciled with 6.1-6.8, 7.x, 12.2, 13.1, 15.4
-- and the choices listed in docs/DECISIONS.md.
--
-- Conventions (6.2):
--   * No foreign keys. "References X" is written in column comments; orphan rows
--     are found by a check job (section 16).
--   * Hashes are raw bytea (sha256 = 32 bytes, sha1 = 20 bytes). The API renders
--     them as "sha256:<64 hex>".
--   * Enums are smallint; every value is documented in the column comment and
--     mirrored as Go constants in internal/core.
--   * Timestamps are timestamptz, stored in UTC.
--   * Paths are absolute, NFC-normalised, start with "/", never end with "/".
--   * IDs other than seq are "<prefix>_" + ULID text: d_ draft, k_ key,
--     u_ upload, wh_ webhook, j_ bridge job.
--
-- Tables created here (used by v0.1 unless noted under Retention below):
--   refs, changesets, changeset_files, paths, path_versions, dir_versions,
--   blobs, uploads, drafts, draft_scopes, draft_files, draft_revisions,
--   draft_file_revs, draft_conflicts, access_keys, idempotency_keys,
--   audit_log, audit_chain_head, outbox, webhooks, merge_rules, repos,
--   git_map, git_commits, export_trees, bridge_jobs, leases,
--   retention_rule_sets, retention_rules, pruned_ranges, retention_progress
--
-- Retention ("keep only the latest versions of some paths", 6.13, added
-- 2026-12-18). v0.1 parses the retention: section of .hum/merge.yaml, compiles
-- it into retention_rule_sets / retention_rules at merge time, serves
-- GET /retention, and skips those paths in git export (12.11). The prune job
-- ships in v0.2 (7.13). The following are created now but stay empty / unused
-- until then, because the table shapes and the export rule must be fixed before
-- the first export (12.4) and adding an index to path_versions later is slow:
--   pruned_ranges, retention_progress, blobs.reclaim_after, blobs.reclaimed_at,
--   index pv_blob, index blobs_reclaim.
--
-- Tables deliberately NOT created in v0.1 (add them in later migrations):
--   pointers           6.3      green line (main-green) and tags; green line is v0.2+
--   approvals          6.6/14   review approvals; review rules are after v0.1
--   attestations       6.6/7.10 verification evidence; after v0.1
--   acl_rules          6.8/13.2 directory ACLs from .hum/policy.yaml; v0.1 only
--                               checks the paths/ops on the access key
--   snapshots          6.8/8.5  snapshot tarballs; after v0.1
--   webhook_deliveries 6.7      merged into webhooks (delivery state lives on the
--                               webhook row, as in 15.4 "subscriptions")
--   read_audit_hourly  13.6     read audit roll-ups; after v0.1
--
-- Columns that exist only for later features (stacking into a parent draft,
-- forks, levels, secret scanning, purge) are kept where 6.9 already had them,
-- so later versions do not need to rewrite hot tables. They are marked
-- "reserved" below and are not read by v0.1 code.

-- +goose Up

-- ---------------------------------------------------------------------------
-- 6.3 Lines and the change log
-- ---------------------------------------------------------------------------

CREATE TABLE refs (
  ref_id        smallint    PRIMARY KEY,
  name          text        NOT NULL UNIQUE,
  kind          smallint    NOT NULL,
  fork_ref_id   smallint,
  fork_seq      bigint,
  head_seq      bigint      NOT NULL DEFAULT 0,
  head_hash     bytea       NOT NULL,
  version       bigint      NOT NULL DEFAULT 0,
  frozen        boolean     NOT NULL DEFAULT false,
  frozen_reason text,
  created_at    timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE  refs IS 'One row per line (6.3). v0.1 uses main (ref_id 1) and legacy/<repo> lines created by git import (12.2).';
COMMENT ON COLUMN refs.name IS 'main | legacy/<repo name> | release/<name> (release lines are after v0.1).';
COMMENT ON COLUMN refs.kind IS '1 main, 2 release (reserved), 3 legacy (read-only imported history).';
COMMENT ON COLUMN refs.fork_ref_id IS 'Release lines only (reserved): refs.ref_id this line forked from.';
COMMENT ON COLUMN refs.head_seq IS 'Head version number; 0 = empty line. Versions are contiguous from 1.';
COMMENT ON COLUMN refs.head_hash IS 'Chain hash of the head changeset; 32 zero bytes for an empty line.';
COMMENT ON COLUMN refs.version IS 'CAS counter (7.4 step 10). Bumped on every move or admin change; merges compare-and-swap on this, not on head_seq.';
COMMENT ON COLUMN refs.frozen IS 'Writes rejected with 423 FROZEN while true. Freeze API is after v0.1; the flag is honoured by merge already.';

CREATE TABLE changesets (
  ref_id            smallint    NOT NULL,
  seq               bigint      NOT NULL,
  hash              bytea       NOT NULL UNIQUE,
  parent_hash       bytea       NOT NULL,
  kind              smallint    NOT NULL,
  message           text        NOT NULL,
  author            text        NOT NULL,
  author_name       text        NOT NULL,
  author_email      text        NOT NULL,
  on_behalf_of      text,
  actor_kind        smallint    NOT NULL,
  key_id            text,
  agent_session     text,
  agent_runtime     text,
  agent_model       text,
  ticket            text,
  labels            jsonb,
  draft_id          text,
  draft_rev         int,
  auto_merged_files int         NOT NULL DEFAULT 0,
  approvals         jsonb,
  file_count        int         NOT NULL,
  created_at        timestamptz NOT NULL,
  PRIMARY KEY (ref_id, seq)
);
COMMENT ON TABLE  changesets IS 'One atomic change on a line, written as <ref>@<seq> (6.3). Chain-hashed: hash = sha256(parent_hash || canonical text "hum-changeset-v1").';
COMMENT ON COLUMN changesets.kind IS '1 normal, 2 revert (reserved), 3 import, 4 cherry-pick (reserved), 5 purge placeholder (reserved).';
COMMENT ON COLUMN changesets.message IS 'Normalised at merge time (UTF-8, \n line ends, trailing spaces stripped, no leading/trailing blank lines) so git export only concatenates (12.4).';
COMMENT ON COLUMN changesets.author IS 'Principal from the access key: user:<name> or app:<name>; import uses the mapped identity or import:<email>. Never taken from request headers.';
COMMENT ON COLUMN changesets.author_name IS 'Display name snapshot used by deterministic git export (12.4). Copied from the key at merge time, or from the git commit on import. Added vs 6.9, see DECISIONS.';
COMMENT ON COLUMN changesets.author_email IS 'Email snapshot used by deterministic git export (12.4). Added vs 6.9, see DECISIONS.';
COMMENT ON COLUMN changesets.actor_kind IS '1 human, 2 agent, 3 service, 4 import (origin unknown).';
COMMENT ON COLUMN changesets.key_id IS 'access_keys.key_id that performed the merge; NULL for imported changesets.';
COMMENT ON COLUMN changesets.labels IS 'String-to-string labels copied from the key (6.3). Enters the hash via labels-sha256.';
COMMENT ON COLUMN changesets.draft_id IS 'drafts.draft_id this changeset came from (NULL for imports).';
COMMENT ON COLUMN changesets.auto_merged_files IS 'How many files were produced by an automatic merge (diff3/append). Not part of the hash.';
COMMENT ON COLUMN changesets.approvals IS 'Reserved: review snapshot at merge time (section 14). Always NULL in v0.1. Not part of the hash.';
COMMENT ON COLUMN changesets.created_at IS 'Merge time; enters the hash as RFC 3339 UTC with microseconds; git export truncates to seconds (12.4).';
CREATE INDEX cs_ticket  ON changesets (ticket)        WHERE ticket IS NOT NULL;
CREATE INDEX cs_session ON changesets (agent_session) WHERE agent_session IS NOT NULL;

CREATE TABLE changeset_files (
  ref_id       smallint NOT NULL,
  seq          bigint   NOT NULL,
  path_id      bigint   NOT NULL,
  op           smallint NOT NULL,
  old_blob     bytea,
  new_blob     bytea,
  old_mode     smallint,
  new_mode     smallint,
  merge_kind   smallint NOT NULL DEFAULT 0,
  renamed_from bigint,
  PRIMARY KEY (ref_id, seq, path_id)
);
COMMENT ON TABLE  changeset_files IS 'Files touched by each changeset (6.3). Drives file history (Q4) and "who touched these paths since h" (Q5, merge retry).';
COMMENT ON COLUMN changeset_files.path_id IS 'paths.path_id (files only, never directories).';
COMMENT ON COLUMN changeset_files.op IS '1 add, 2 modify, 3 delete, 4 mode only (API op "chmod").';
COMMENT ON COLUMN changeset_files.old_blob IS 'sha256 before the change; NULL for add.';
COMMENT ON COLUMN changeset_files.new_blob IS 'sha256 after the change; NULL for delete.';
COMMENT ON COLUMN changeset_files.new_mode IS 'Mode: 1 file (100644), 2 exec (100755), 3 symlink (120000), 4 gitlink (160000).';
COMMENT ON COLUMN changeset_files.merge_kind IS '0 taken from the draft as-is, 1 diff3 auto-merge, 2 append auto-merge, 3 json (reserved), 4 ast (reserved).';
COMMENT ON COLUMN changeset_files.renamed_from IS 'Reserved: rename source path_id filled by a later background job. Always NULL in v0.1.';
CREATE INDEX cf_path_hist ON changeset_files (path_id, ref_id, seq DESC);

-- ---------------------------------------------------------------------------
-- 6.4 File state: path registry and interval tables
-- ---------------------------------------------------------------------------

CREATE TABLE paths (
  path_id   bigint   GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  path      text     NOT NULL,
  is_dir    boolean  NOT NULL,
  parent_id bigint,
  name      text     NOT NULL,
  name_fold text     NOT NULL,
  depth     smallint NOT NULL,
  UNIQUE (path, is_dir)
);
COMMENT ON TABLE  paths IS 'Append-only path registry (6.4). Rows are inserted outside the merge transaction with ON CONFLICT DO NOTHING; unused rows are harmless.';
COMMENT ON COLUMN paths.path IS 'NFC, absolute, no trailing slash, e.g. /hum/internal/merge/diff3.go. The root is "/".';
COMMENT ON COLUMN paths.parent_id IS 'paths.path_id of the containing directory; NULL only for the root row.';
COMMENT ON COLUMN paths.name_fold IS 'NFC(casefold(NFC(last segment))) computed in Go (golang.org/x/text/cases Fold), not lower(). Changing the algorithm means recomputing the column (6.2).';
COMMENT ON COLUMN paths.depth IS '0 for the root, 1 for top-level directories (repos).';
CREATE INDEX paths_parent ON paths (parent_id);
CREATE INDEX paths_prefix ON paths (path text_pattern_ops);

CREATE TABLE path_versions (
  ref_id    smallint NOT NULL,
  path_id   bigint   NOT NULL,
  from_seq  bigint   NOT NULL,
  to_seq    bigint,
  parent_id bigint   NOT NULL,
  name_fold text     NOT NULL,
  blob      bytea    NOT NULL,
  mode      smallint NOT NULL,
  size      bigint   NOT NULL,
  PRIMARY KEY (ref_id, path_id, from_seq)
);
COMMENT ON TABLE  path_versions IS 'Interval table (6.4): file path_id has content blob for versions [from_seq, to_seq). Reading main@N is one index probe (Q1).';
COMMENT ON COLUMN path_versions.to_seq IS 'Exclusive end; NULL = still live. Delete = close the interval; no tombstone rows.';
COMMENT ON COLUMN path_versions.parent_id IS 'Denormalised containing directory (paths.path_id) for directory listing.';
COMMENT ON COLUMN path_versions.name_fold IS 'Denormalised for the live-name unique index (case collisions).';
COMMENT ON COLUMN path_versions.blob IS 'sha256 of the content (blobs.sha256).';
COMMENT ON COLUMN path_versions.mode IS 'Same values as changeset_files.new_mode.';
CREATE INDEX pv_head_dir ON path_versions (ref_id, parent_id) WHERE to_seq IS NULL;
CREATE INDEX pv_dir_hist ON path_versions (ref_id, parent_id, from_seq);
CREATE UNIQUE INDEX pv_live_name ON path_versions (ref_id, parent_id, name_fold) WHERE to_seq IS NULL;
-- "Is this blob still used by any version?" Needed by the retention prune job
-- (6.13 step 4, v0.2) and GC (v0.3). Created now because building it later on
-- the largest table is slow; its write cost is to be checked in the load test
-- (acceptance items 19 and 20). Unused by v0.1 queries.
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
COMMENT ON TABLE  dir_versions IS 'Directory existence intervals (6.4). No empty directories (like git); the root "/" has no rows.';
COMMENT ON COLUMN dir_versions.dir_id IS 'paths.path_id of a row with is_dir = true.';
COMMENT ON COLUMN dir_versions.live_children IS 'Direct children (files + subdirectories); maintained only on the live row (7.4 applyDirDeltas).';
CREATE INDEX dv_head_dir ON dir_versions (ref_id, parent_id) WHERE to_seq IS NULL;
CREATE INDEX dv_dir_hist ON dir_versions (ref_id, parent_id, from_seq);
CREATE UNIQUE INDEX dv_live_name ON dir_versions (ref_id, parent_id, name_fold) WHERE to_seq IS NULL;

-- ---------------------------------------------------------------------------
-- 6.5 Content: blob registry and per-draft upload staging
-- ---------------------------------------------------------------------------

CREATE TABLE blobs (
  sha256      bytea       NOT NULL,
  level       smallint    NOT NULL,
  size        bigint      NOT NULL,
  stored_size bigint      NOT NULL,
  compression smallint    NOT NULL,
  git_sha1    bytea       NOT NULL,
  is_text     boolean     NOT NULL,
  line_count  int,
  scan_state  smallint    NOT NULL DEFAULT 0,
  purged_at     timestamptz,
  reclaim_after timestamptz,
  reclaimed_at  timestamptz,
  created_at    timestamptz NOT NULL,
  PRIMARY KEY (sha256, level)
);
COMMENT ON TABLE  blobs IS 'Content object registry (6.5). Bytes live in object storage at blobs/l{level}/{hex[0:2]}/{hex[2:4]}/{hex}[.zst].';
COMMENT ON COLUMN blobs.level IS 'Confidentiality level: 0 public, 1 internal, 2 restricted. v0.1 writes 1 for everything (levels are after v0.1, 13.4).';
COMMENT ON COLUMN blobs.compression IS '0 none, 1 zstd.';
COMMENT ON COLUMN blobs.git_sha1 IS 'sha1("blob " || size || "\0" || content); lets export compute git trees without reading content (12.4).';
COMMENT ON COLUMN blobs.is_text IS 'Eligible for line-based three-way merge and line-range reads (else 422 NOT_TEXT).';
COMMENT ON COLUMN blobs.line_count IS 'Filled lazily on the first line-range read (8.1).';
COMMENT ON COLUMN blobs.scan_state IS '0 not scanned (v0.1), 1 pending, 2 clean, 3 suspected secret, 4 released by admin. Reserved beyond 0 in v0.1.';
COMMENT ON COLUMN blobs.purged_at IS 'Reserved: hard delete (13.9). Always NULL in v0.1.';
COMMENT ON COLUMN blobs.reclaim_after IS 'Set by the retention prune job (6.13, v0.2) when it deletes interval rows using this blob: after this time re-check references and delete the object. Always NULL in v0.1.';
COMMENT ON COLUMN blobs.reclaimed_at IS 'Object deleted because of retention (6.13), kept apart from purged_at (admin hard delete): reads answer 410 VERSION_PRUNED vs 410 PURGED. Always NULL in v0.1.';
CREATE INDEX blobs_reclaim ON blobs (reclaim_after)
  WHERE reclaim_after IS NOT NULL AND reclaimed_at IS NULL;

CREATE TABLE uploads (
  upload_id    text        PRIMARY KEY,
  draft_id     text        NOT NULL,
  key_id       text        NOT NULL,
  sha256       bytea       NOT NULL,
  size         bigint      NOT NULL,
  state        smallint    NOT NULL,
  staging_key  text        NOT NULL,
  multipart_id text,
  git_sha1     bytea,
  is_text      boolean,
  compression  smallint,
  stored_size  bigint,
  created_at   timestamptz NOT NULL,
  expires_at   timestamptz NOT NULL
);
COMMENT ON TABLE  uploads IS 'Per-draft upload staging (6.5, 7.3). Content is archived into blobs only when a change attaches it to a path. v0.1 never deletes staging (no GC).';
COMMENT ON COLUMN uploads.upload_id IS 'u_ + ULID.';
COMMENT ON COLUMN uploads.draft_id IS 'drafts.draft_id; other drafts cannot use this upload.';
COMMENT ON COLUMN uploads.key_id IS 'access_keys.key_id of the uploader.';
COMMENT ON COLUMN uploads.state IS '1 receiving, 2 received, 3 verified, 4 attached to a path, 5 void (hash mismatch or expired).';
COMMENT ON COLUMN uploads.staging_key IS 'Object storage key staging/{draft_id}/{upload_id}.';
COMMENT ON COLUMN uploads.multipart_id IS 'Reserved: S3 multipart id for uploads over 100 MB (after v0.1).';
COMMENT ON COLUMN uploads.expires_at IS 'Unattached uploads become collectable after this (suggested 7 days grace; GC is after v0.1).';
CREATE INDEX uploads_draft ON uploads (draft_id, sha256);
CREATE INDEX uploads_gc    ON uploads (state, expires_at);

-- ---------------------------------------------------------------------------
-- 6.6 Drafts
-- ---------------------------------------------------------------------------

CREATE TABLE drafts (
  draft_id         text        PRIMARY KEY,
  ref_id           smallint    NOT NULL,
  base_seq         bigint      NOT NULL,
  base_from        smallint    NOT NULL,
  stacked_on       text,
  stacked_on_rev   int,
  target_kind      smallint    NOT NULL DEFAULT 1,
  forked_from      text,
  forked_from_rev  int,
  rev              int         NOT NULL DEFAULT 0,
  state            smallint    NOT NULL,
  review_requested boolean     NOT NULL DEFAULT false,
  title            text,
  owner            text        NOT NULL,
  key_id           text        NOT NULL,
  agent_session    text,
  agent_runtime    text,
  agent_model      text,
  ticket           text,
  kind             smallint    NOT NULL DEFAULT 1,
  last_active_at   timestamptz NOT NULL,
  expires_at       timestamptz NOT NULL,
  merged_seq       bigint,
  merged_unchanged boolean     NOT NULL DEFAULT false,
  closed_at        timestamptz,
  created_at       timestamptz NOT NULL,
  updated_at       timestamptz NOT NULL
);
COMMENT ON TABLE  drafts IS 'Server-side drafts (6.6, state machine 7.1). The draft row itself is CAS-ed on rev for every write.';
COMMENT ON COLUMN drafts.draft_id IS 'd_ + ULID.';
COMMENT ON COLUMN drafts.merged_unchanged IS 'true = closed as merged without a changeset because every file equalled main@merged_seq (7.4 step 7a, 7.14). Added vs 6.9.';
COMMENT ON COLUMN drafts.ref_id IS 'Line this draft merges into (refs.ref_id); main in v0.1.';
COMMENT ON COLUMN drafts.base_seq IS 'Version of the line the draft is based on; for a stacked draft, the base of the draft below.';
COMMENT ON COLUMN drafts.base_from IS 'How the base was chosen, informational only: 1 main head, 2 green line (reserved), 3 explicit version.';
COMMENT ON COLUMN drafts.stacked_on IS 'drafts.draft_id this draft is stacked on (7.6, v0.1 Sunday scope). NULL = based on the line.';
COMMENT ON COLUMN drafts.target_kind IS '1 merge into the line; 2 fold into parent draft = stacked_on (child drafts, reserved after v0.1).';
COMMENT ON COLUMN drafts.forked_from IS 'Reserved: forked from drafts.draft_id at forked_from_rev (after v0.1).';
COMMENT ON COLUMN drafts.rev IS 'Current revision number; +1 per submitted revision; CAS key for writes (412 REV_MISMATCH).';
COMMENT ON COLUMN drafts.state IS '1 open, 2 in_review, 3 mergeable, 4 conflicted, 5 merged, 6 abandoned, 7 expired, 8 folded into parent. v0.1 uses 1, 4, 5, 6, 7.';
COMMENT ON COLUMN drafts.review_requested IS 'Reserved for review rules (section 14). Always false in v0.1.';
COMMENT ON COLUMN drafts.owner IS 'Principal from the key that opened the draft.';
COMMENT ON COLUMN drafts.kind IS '1 normal, 2 temporary draft created by POST /commit (reserved, after v0.1).';
COMMENT ON COLUMN drafts.last_active_at IS 'Last write/sync/read of the draft; active-change hints expire relative to it (7.9).';
COMMENT ON COLUMN drafts.expires_at IS 'Default last write + 14 days (7.1).';
COMMENT ON COLUMN drafts.closed_at IS 'Entered a terminal state; abandoned/expired drafts can be restored for 30 days.';
CREATE INDEX drafts_stacked ON drafts (stacked_on) WHERE stacked_on IS NOT NULL;
CREATE INDEX drafts_expiry  ON drafts (state, expires_at);
CREATE INDEX drafts_session ON drafts (agent_session);
CREATE INDEX drafts_owner   ON drafts (owner, state);

CREATE TABLE draft_scopes (
  draft_id text NOT NULL,
  prefix   text NOT NULL,
  PRIMARY KEY (draft_id, prefix)
);
COMMENT ON TABLE  draft_scopes IS 'Paths a draft declared it will change (6.6). Writes outside them fail with OUT_OF_DRAFT_SCOPE; also feeds active-change hints (Q7b).';
COMMENT ON COLUMN draft_scopes.prefix IS 'Ends with "/" for a directory prefix, otherwise a single file. No wildcards in v0.1.';
CREATE INDEX draft_scopes_prefix ON draft_scopes (prefix text_pattern_ops);

CREATE TABLE draft_files (
  draft_id  text     NOT NULL,
  path_id   bigint   NOT NULL,
  base_blob bytea,
  base_mode smallint,
  new_blob  bytea,
  new_mode  smallint,
  rev       int      NOT NULL,
  PRIMARY KEY (draft_id, path_id)
);
COMMENT ON TABLE  draft_files IS 'Current state of every path the draft changed (6.6).';
COMMENT ON COLUMN draft_files.base_blob IS 'Content of the path in the draft''s base view when the draft first touched it (NULL = absent). This is the common ancestor for the three-way merge (7.4 step 4).';
COMMENT ON COLUMN draft_files.new_blob IS 'New content; NULL = delete.';
COMMENT ON COLUMN draft_files.rev IS 'Revision that last changed this path.';
CREATE INDEX df_path ON draft_files (path_id);

CREATE TABLE draft_revisions (
  draft_id      text        NOT NULL,
  rev           int         NOT NULL,
  kind          smallint    NOT NULL,
  author        text        NOT NULL,
  key_id        text,
  agent_session text,
  base_seq      bigint      NOT NULL,
  message       text,
  idem_key      text,
  created_at    timestamptz NOT NULL,
  PRIMARY KEY (draft_id, rev)
);
COMMENT ON TABLE  draft_revisions IS 'One row per revision (6.6).';
COMMENT ON COLUMN draft_revisions.kind IS '1 changes, 2 rebase (sync), 3 resolve, 4 child folded in (reserved), 5 follow stacked parent, 6 fork created (reserved).';

CREATE TABLE draft_file_revs (
  draft_id  text     NOT NULL,
  rev       int      NOT NULL,
  path_id   bigint   NOT NULL,
  base_blob bytea,
  base_mode smallint,
  new_blob  bytea,
  new_mode  smallint,
  PRIMARY KEY (draft_id, path_id, rev)
);
COMMENT ON TABLE draft_file_revs IS 'Per-file state after each revision (6.6). The draft at revision r = for each path the last row with rev <= r (Q6). Used by draft/<id>@rN reads and draft diffs.';

CREATE TABLE draft_conflicts (
  draft_id    text        NOT NULL,
  path_id     bigint      NOT NULL,
  rev         int         NOT NULL,
  kind        smallint    NOT NULL,
  against     text        NOT NULL,
  base_blob   bytea,
  target_blob bytea,
  draft_blob  bytea,
  detail      jsonb,
  created_at  timestamptz NOT NULL,
  PRIMARY KEY (draft_id, path_id)
);
COMMENT ON TABLE  draft_conflicts IS 'Unresolved conflicts on a draft (6.6, 7.5). Cleared only by an explicit resolve; plain writes to these paths get 409 CONFLICT_UNRESOLVED.';
COMMENT ON COLUMN draft_conflicts.kind IS '1 both_modified, 2 modify_delete, 3 add_add, 4 binary, 5 mode, 6 regenerate (reserved), 7 case_collision, 8 file_dir, 9 stack_parent_gone.';
COMMENT ON COLUMN draft_conflicts.against IS '"main@1042" or "draft/d_x@r5": the side we tried to merge with (API field "against").';
COMMENT ON COLUMN draft_conflicts.target_blob IS 'Content on the target side (main or the draft below). API name: target.';
COMMENT ON COLUMN draft_conflicts.draft_blob IS 'Content on the draft side. API name: draft.';
COMMENT ON COLUMN draft_conflicts.detail IS 'Hunks with line ranges, the other path for name collisions, target_changes provenance; shape = API Conflict object minus the three hashes.';

-- ---------------------------------------------------------------------------
-- 6.7 / 13.1 Access keys, idempotency, audit chain, events
-- ---------------------------------------------------------------------------

CREATE TABLE access_keys (
  key_id         text        PRIMARY KEY,
  secret_sha256  bytea       NOT NULL UNIQUE,
  name           text,
  principal      text        NOT NULL,
  author_name    text        NOT NULL,
  author_email   text        NOT NULL,
  kind           smallint    NOT NULL,
  paths          text[]      NOT NULL,
  ops            text[]      NOT NULL,
  max_level      smallint    NOT NULL DEFAULT 1,
  parent_key_id  text,
  issued_by      text        NOT NULL,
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
COMMENT ON TABLE  access_keys IS 'Access keys = role cards (6.7, 13.1). Plaintext "hum_" + 43 base64url chars is shown once at issue; only its sha256 is stored. Lookup is by secret_sha256 on every request (no cache, revocation is immediate).';
COMMENT ON COLUMN access_keys.key_id IS 'k_ + ULID. Public identifier shown in audit, events and errors; not derivable from the secret.';
COMMENT ON COLUMN access_keys.secret_sha256 IS 'sha256 of the full plaintext key (including the hum_ prefix).';
COMMENT ON COLUMN access_keys.principal IS 'Who the key acts as: user:<name> or app:<name>.';
COMMENT ON COLUMN access_keys.author_name IS 'Display name written into changesets and git export (12.4). Child keys inherit it. Added vs 6.9.';
COMMENT ON COLUMN access_keys.author_email IS 'Email written into changesets and git export. Added vs 6.9.';
COMMENT ON COLUMN access_keys.kind IS '1 person, 2 service, 3 agent session, 4 read-only build (reserved).';
COMMENT ON COLUMN access_keys.paths IS 'Path prefixes the key may touch; "/" = everything; a prefix ending with "/" is a directory, otherwise one file. Replaces grants jsonb of 6.9 (see DECISIONS).';
COMMENT ON COLUMN access_keys.ops IS 'Operations: read, write, merge, admin, issue (v0.1); review, attest, act_for (reserved). merge replaces the can_merge column of 6.9.';
COMMENT ON COLUMN access_keys.max_level IS 'Reserved: highest confidentiality level (13.4). Not enforced in v0.1.';
COMMENT ON COLUMN access_keys.parent_key_id IS 'access_keys.key_id that issued this key. Child paths/ops/expiry must be subsets of the parent; revoking a parent revokes descendants.';
COMMENT ON COLUMN access_keys.agent_session IS 'Required for kind 3; provenance on every write comes from here, never from request headers.';
COMMENT ON COLUMN access_keys.labels IS 'String-to-string labels from the issuer, copied into changesets.';
COMMENT ON COLUMN access_keys.expires_at IS 'Required for session keys (suggested max 12h); NULL = no expiry.';
COMMENT ON COLUMN access_keys.last_used_at IS 'Updated at most once per minute.';
CREATE INDEX keys_principal ON access_keys (principal);
CREATE INDEX keys_parent    ON access_keys (parent_key_id);
CREATE INDEX keys_session   ON access_keys (agent_session);
CREATE INDEX keys_expiry    ON access_keys (expires_at) WHERE revoked_at IS NULL;

CREATE TABLE idempotency_keys (
  scope_hash     bytea       PRIMARY KEY,
  principal      text        NOT NULL,
  method         text        NOT NULL,
  route          text        NOT NULL,
  idem_key       text        NOT NULL,
  request_sha256 bytea       NOT NULL,
  state          smallint    NOT NULL,
  locked_until   timestamptz,
  status_code    smallint,
  response       jsonb,
  created_at     timestamptz NOT NULL
);
COMMENT ON TABLE  idempotency_keys IS 'Idempotency records (6.7, 7.7). Retained 14 days for every write (see DECISIONS), then deleted by a daily job.';
COMMENT ON COLUMN idempotency_keys.scope_hash IS 'sha256(principal \n method \n route template \n Idempotency-Key).';
COMMENT ON COLUMN idempotency_keys.request_sha256 IS 'sha256 of the canonicalised request body; mismatch on reuse = 422 IDEM_KEY_REUSED.';
COMMENT ON COLUMN idempotency_keys.state IS '1 in progress (placeholder), 2 done.';
COMMENT ON COLUMN idempotency_keys.locked_until IS 'Placeholder lease (suggested 60s); an expired lease may be taken over.';
COMMENT ON COLUMN idempotency_keys.response IS 'Stored final result: 2xx and deterministic 4xx only. Not stored: REF_MOVED, IDEM_IN_PROGRESS, RATE_LIMITED, 5xx.';
CREATE INDEX idem_gc ON idempotency_keys (created_at);

CREATE TABLE audit_log (
  id            bigint      PRIMARY KEY,
  at            timestamptz NOT NULL,
  principal     text        NOT NULL,
  key_id        text,
  on_behalf_of  text,
  agent_session text,
  action        text        NOT NULL,
  target        text        NOT NULL,
  result        smallint    NOT NULL,
  error_code    text,
  idem_key      text,
  detail        jsonb,
  prev_hash     bytea       NOT NULL,
  hash          bytea       NOT NULL
);
COMMENT ON TABLE  audit_log IS 'Write/admin operation log with a hash chain (6.7, 13.7). Gap-free id; hash = sha256(prev_hash || canonical line text "hum-audit-v1"). Not partitioned in v0.1.';
COMMENT ON COLUMN audit_log.id IS 'Chain position, contiguous from 1. Taken from audit_chain_head under FOR UPDATE, never from a sequence.';
COMMENT ON COLUMN audit_log.action IS 'draft.create, draft.changes, draft.scope, draft.rebase, draft.resolve, draft.merge, draft.abandon, draft.restore, key.issue, key.revoke, repo.create, import.start, export.start, webhook.create, webhook.delete ...';
COMMENT ON COLUMN audit_log.target IS 'draft/d_..., main@1043, key/k_..., repo/hum, webhook/wh_...';
COMMENT ON COLUMN audit_log.result IS '1 ok, 2 denied/failed (denied writes are logged too, so probing is visible), 3 unchanged (write accepted but content equalled the current version, no new version; 7.14).';
COMMENT ON COLUMN audit_log.error_code IS 'apierr code when result = 2. Added vs 6.9 (13.7 records the result code).';
COMMENT ON COLUMN audit_log.detail IS 'Key parameters; never file contents or key secrets. Enters the hash via its sha256.';

CREATE TABLE audit_chain_head (
  one  boolean PRIMARY KEY DEFAULT true CHECK (one),
  id   bigint  NOT NULL,
  hash bytea   NOT NULL
);
COMMENT ON TABLE audit_chain_head IS 'Single row holding the audit chain head. Locked FOR UPDATE as the last statement of each audited transaction (~1 ms).';

CREATE TABLE outbox (
  event_id   bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  type       text        NOT NULL,
  schema     smallint    NOT NULL DEFAULT 1,
  ref_id     smallint,
  seq        bigint,
  draft_id   text,
  prefixes   text[]      NOT NULL DEFAULT '{}',
  paths      text[],
  actor      jsonb       NOT NULL,
  payload    jsonb       NOT NULL,
  created_at timestamptz NOT NULL
);
COMMENT ON TABLE  outbox IS 'Events written in the same transaction as the business change (6.7, 15.4); event_id is the global cursor for GET /events and webhooks. pg_notify(''hum_events'', event_id) is sent in the same tx. Kept 30 days after delivery.';
COMMENT ON COLUMN outbox.type IS 'v0.1: changeset.merged, draft.conflict, draft.created, draft.revised (15.2).';
COMMENT ON COLUMN outbox.prefixes IS 'Top-level (and second-level) directories touched, for prefix subscriptions.';
COMMENT ON COLUMN outbox.paths IS 'All paths touched, for permission filtering at delivery time.';
COMMENT ON COLUMN outbox.actor IS 'Provenance from the key: principal, key_id, session, runtime, model, ticket, labels.';
COMMENT ON COLUMN outbox.payload IS 'The event "data" object; no file contents, no secrets (15.3).';
CREATE INDEX outbox_gc ON outbox (created_at);

CREATE TABLE webhooks (
  hook_id         text        PRIMARY KEY,
  key_id          text        NOT NULL,
  url             text        NOT NULL,
  types           text[]      NOT NULL DEFAULT '{}',
  prefixes        text[]      NOT NULL DEFAULT '{}',
  secret_enc      bytea       NOT NULL,
  owner           text        NOT NULL,
  state           smallint    NOT NULL DEFAULT 1,
  cursor          bigint      NOT NULL,
  attempts        int         NOT NULL DEFAULT 0,
  next_attempt_at timestamptz,
  last_status     int,
  last_error      text,
  created_at      timestamptz NOT NULL
);
COMMENT ON TABLE  webhooks IS 'Push subscriptions plus their delivery cursor (6.7 webhooks + webhook_deliveries merged, shape of 15.4 subscriptions). One delivery worker per hook (leases), strictly in event_id order, at-least-once.';
COMMENT ON COLUMN webhooks.hook_id IS 'wh_ + ULID.';
COMMENT ON COLUMN webhooks.key_id IS 'Key the hook was registered with; events are filtered by this key''s paths at delivery time. Revoked/expired key pauses the hook.';
COMMENT ON COLUMN webhooks.types IS 'Event types to deliver; empty = all.';
COMMENT ON COLUMN webhooks.prefixes IS 'Path prefixes to deliver; empty = all the key can read.';
COMMENT ON COLUMN webhooks.secret_enc IS 'HMAC signing secret encrypted with the server master key (HUM_MASTER_KEY). Plaintext is returned once at creation.';
COMMENT ON COLUMN webhooks.state IS '1 active, 2 retrying, 3 paused.';
COMMENT ON COLUMN webhooks.cursor IS 'Last event_id acknowledged with 2xx. Set to the current max event_id at creation (no backfill).';
COMMENT ON COLUMN webhooks.next_attempt_at IS 'Exponential backoff, capped at 10 minutes (15.4).';

-- ---------------------------------------------------------------------------
-- 6.8 Merge rules, repos, git bridge, leases
-- ---------------------------------------------------------------------------

CREATE TABLE merge_rules (
  repo_id          smallint NOT NULL,
  ord              int      NOT NULL,
  pattern          text     NOT NULL,
  strategy         smallint NOT NULL,
  options          jsonb,
  allow_auto_merge boolean  NOT NULL DEFAULT true,
  source_seq       bigint   NOT NULL,
  PRIMARY KEY (repo_id, ord)
);
COMMENT ON TABLE  merge_rules IS 'Per-path merge strategy compiled from <repo>/.hum/merge.yaml in the merge transaction that changes that file (6.8, 7.5). First match wins; default is text. The retention: section of the same file compiles into retention_rules in the same step (6.13).';
COMMENT ON COLUMN merge_rules.pattern IS 'Pattern relative to the repo root; supports * and **.';
COMMENT ON COLUMN merge_rules.strategy IS '1 text (diff3, default), 2 append, 3 regenerate (reserved), 4 json (reserved), 5 ast (reserved), 6 none (binary default).';
COMMENT ON COLUMN merge_rules.allow_auto_merge IS 'Reserved for review rules: false sends any auto-merge back to review. Always true in v0.1.';
COMMENT ON COLUMN merge_rules.source_seq IS 'main@N whose merge.yaml produced this row.';

CREATE TABLE repos (
  repo_id             smallint    PRIMARY KEY,
  prefix              text        NOT NULL UNIQUE,
  name                text        NOT NULL UNIQUE,
  mode                smallint    NOT NULL,
  remote_url          text,
  default_branch      text,
  export_remote       text,
  export_rule_version smallint,
  legacy_ref_id       smallint,
  cutover_seq         bigint,
  last_exported_seq   bigint,
  last_exported_sha   bytea,
  created_at          timestamptz NOT NULL
);
COMMENT ON TABLE  repos IS 'A repo = a top-level prefix of the namespace (6.8, called mount in sections 5 and 12). Every written path must fall under a registered repo in v0.1.';
COMMENT ON COLUMN repos.prefix IS 'e.g. /hum/ (with trailing slash). v0.1 allows exactly one level below the root; nested mounts are later.';
COMMENT ON COLUMN repos.mode IS '1 normal (hum is the source), 2 follow (reserved: shadow run, external git is the source), 3 frozen (reserved).';
COMMENT ON COLUMN repos.remote_url IS 'Source git repo used by the last import (12.2). Added vs 6.9.';
COMMENT ON COLUMN repos.default_branch IS 'Branch imported from remote_url. Added vs 6.9.';
COMMENT ON COLUMN repos.export_remote IS 'Where exports are pushed (NULL = export without pushing).';
COMMENT ON COLUMN repos.export_rule_version IS 'Export rule version frozen at the first export (12.4). Added vs 6.9.';
COMMENT ON COLUMN repos.legacy_ref_id IS 'refs.ref_id of legacy/<name> holding imported history.';
COMMENT ON COLUMN repos.cutover_seq IS 'main seq of the import snapshot changeset (kind 3); main history for this prefix starts here.';
COMMENT ON COLUMN repos.last_exported_sha IS 'git commit sha1 (20 bytes) of the last exported commit; parent of the next export.';

CREATE TABLE git_map (
  repo_id  smallint NOT NULL,
  git_sha  bytea    NOT NULL,
  ref_id   smallint NOT NULL,
  seq      bigint   NOT NULL,
  relation smallint NOT NULL,
  PRIMARY KEY (repo_id, git_sha)
);
COMMENT ON TABLE  git_map IS 'git commit sha1 -> changeset, kept forever so old links resolve (12.2, GET /resolve).';
COMMENT ON COLUMN git_map.relation IS '1 one-to-one, 2 side commit brought in by this merge commit, 3 generated by export, 4 draft preview commit (reserved). Changesets skipped by export (only retention export: skip paths changed, 12.11) get no row: the git commit for main@N is the last relation-3 row with seq <= N (DECISIONS D31).';
CREATE INDEX git_map_cs ON git_map (ref_id, seq);

CREATE TABLE git_commits (
  repo_id         smallint    NOT NULL,
  git_sha         bytea       NOT NULL,
  tree_sha        bytea       NOT NULL,
  parents         bytea[]     NOT NULL,
  author_name     text        NOT NULL,
  author_email    text        NOT NULL,
  author_time     timestamptz NOT NULL,
  author_tz       smallint    NOT NULL,
  committer_name  text        NOT NULL,
  committer_email text        NOT NULL,
  committer_time  timestamptz NOT NULL,
  committer_tz    smallint    NOT NULL,
  message         bytea       NOT NULL,
  extra_headers   bytea,
  PRIMARY KEY (repo_id, git_sha)
);
COMMENT ON TABLE  git_commits IS 'Raw metadata of imported commits (12.2), byte-exact so any old commit can be rebuilt with the same sha.';
COMMENT ON COLUMN git_commits.parents IS 'All parent sha1s in order.';
COMMENT ON COLUMN git_commits.author_tz IS 'UTC offset in minutes.';
COMMENT ON COLUMN git_commits.message IS 'Raw bytes, never normalised.';
COMMENT ON COLUMN git_commits.extra_headers IS 'gpgsig, mergetag, encoding ... raw.';

CREATE TABLE export_trees (
  repo_id   smallint NOT NULL,
  dir_id    bigint   NOT NULL,
  tree_sha1 bytea    NOT NULL,
  entries   int      NOT NULL,
  PRIMARY KEY (repo_id, dir_id)
);
COMMENT ON TABLE  export_trees IS 'Exporter state (12.4): git tree sha1 of each directory as of repos.last_exported_seq. Only directories on changed paths are recomputed. Lets the exporter resume on any instance without a clone.';
COMMENT ON COLUMN export_trees.dir_id IS 'paths.path_id of the directory (the repo prefix directory is the root tree).';
COMMENT ON COLUMN export_trees.entries IS 'Number of entries in the tree object.';

CREATE TABLE bridge_jobs (
  job_id      text        PRIMARY KEY,
  kind        smallint    NOT NULL,
  repo_id     smallint    NOT NULL,
  state       smallint    NOT NULL,
  params      jsonb       NOT NULL,
  progress    jsonb,
  result      jsonb,
  error_code  text,
  error       text,
  created_by  text        NOT NULL,
  key_id      text        NOT NULL,
  created_at  timestamptz NOT NULL,
  started_at  timestamptz,
  finished_at timestamptz,
  updated_at  timestamptz NOT NULL
);
COMMENT ON TABLE  bridge_jobs IS 'Import/export background jobs behind POST /imports and POST /exports. Not in section 6; added because import progress must survive restarts on ephemeral disks (12.2). See DECISIONS.';
COMMENT ON COLUMN bridge_jobs.job_id IS 'j_ + ULID.';
COMMENT ON COLUMN bridge_jobs.kind IS '1 import, 2 export.';
COMMENT ON COLUMN bridge_jobs.state IS '1 queued, 2 running, 3 succeeded, 4 failed.';
COMMENT ON COLUMN bridge_jobs.params IS 'Import: remote_url, branch. Export: push (bool), remote override.';
COMMENT ON COLUMN bridge_jobs.progress IS 'Import: last imported git sha and count, so a restarted process resumes. Export: last exported seq.';
COMMENT ON COLUMN bridge_jobs.result IS 'Import: commits imported, files verified, tree-hash mismatches (must be 0). Export: commits written, head sha, pushed.';
CREATE INDEX bridge_jobs_state ON bridge_jobs (state, created_at);

-- ---------------------------------------------------------------------------
-- 6.13 Retention: keep only the latest versions of some paths
-- ---------------------------------------------------------------------------

CREATE TABLE retention_rule_sets (
  repo_id    smallint    NOT NULL,
  source_seq bigint      NOT NULL,
  rule_count int         NOT NULL,
  created_at timestamptz NOT NULL,
  PRIMARY KEY (repo_id, source_seq)
);
COMMENT ON TABLE  retention_rule_sets IS 'One row each time the retention: section of <repo>/.hum/merge.yaml is merged (6.13). Never deleted: export and prune ask "which rules applied at main@N" = the row with the largest source_seq <= N. Used in v0.1.';
COMMENT ON COLUMN retention_rule_sets.source_seq IS 'main seq whose .hum/merge.yaml produced this set.';
COMMENT ON COLUMN retention_rule_sets.rule_count IS '0 = retention section removed from this seq on (everything kept again).';

CREATE TABLE retention_rules (
  repo_id       smallint NOT NULL,
  source_seq    bigint   NOT NULL,
  ord           int      NOT NULL,
  pattern       text     NOT NULL,
  keep_versions int,
  keep_days     int,
  export_mode   smallint NOT NULL DEFAULT 1,
  PRIMARY KEY (repo_id, source_seq, ord),
  CHECK (keep_versions IS NOT NULL OR keep_days IS NOT NULL),
  CHECK (keep_versions IS NULL OR keep_versions >= 1),
  CHECK (keep_days IS NULL OR keep_days >= 1)
);
COMMENT ON TABLE  retention_rules IS 'Compiled retention rules of one rule set (6.13). First match by ord wins; unmatched paths keep every version. Independent of merge_rules. Used in v0.1 (GET /retention, export skip).';
COMMENT ON COLUMN retention_rules.source_seq IS 'retention_rule_sets.source_seq of the set this rule belongs to.';
COMMENT ON COLUMN retention_rules.pattern IS 'Relative to the repo root; supports * and ** (same syntax as merge_rules).';
COMMENT ON COLUMN retention_rules.keep_versions IS 'Keep the latest N versions of each file (the current one included). NULL = no count limit. Whether a missing value gets a default is open (DECISIONS D27).';
COMMENT ON COLUMN retention_rules.keep_days IS 'Also keep every version replaced within the last N days. NULL = no age limit. With both set, a version is kept if either rule keeps it.';
COMMENT ON COLUMN retention_rules.export_mode IS '1 skip: not exported to git (12.11). The only value for now.';

CREATE TABLE pruned_ranges (
  ref_id          smallint    NOT NULL,
  path_id         bigint      NOT NULL,
  from_seq        bigint      NOT NULL,
  to_seq          bigint      NOT NULL,
  parent_id       bigint      NOT NULL,
  name_fold       text        NOT NULL,
  change_count    int         NOT NULL,
  first_at        timestamptz NOT NULL,
  last_at         timestamptz NOT NULL,
  reclaimed_bytes bigint      NOT NULL DEFAULT 0,
  rule_set_seq    bigint      NOT NULL,
  pruned_at       timestamptz NOT NULL,
  PRIMARY KEY (ref_id, path_id, from_seq)
);
COMMENT ON TABLE  pruned_ranges IS 'Versions whose interval rows were removed by the retention prune job (6.13): the file existed during the whole [from_seq, to_seq), changed change_count times, content reclaimed. Adjacent ranges are merged into one row. Reads in it answer 410 VERSION_PRUNED (8.6). Created in v0.1, written from v0.2; always empty in v0.1.';
COMMENT ON COLUMN pruned_ranges.to_seq IS 'Exclusive. A delete-and-re-add splits the range in two.';
COMMENT ON COLUMN pruned_ranges.parent_id IS 'For listing old versions of a directory (pr_dir): pruned files are still listed, marked pruned.';
COMMENT ON COLUMN pruned_ranges.change_count IS 'Number of versions dropped (the "K changes" shown by hum log).';
COMMENT ON COLUMN pruned_ranges.first_at IS 'Time of the changeset at from_seq.';
COMMENT ON COLUMN pruned_ranges.last_at IS 'Time of the last dropped version.';
COMMENT ON COLUMN pruned_ranges.reclaimed_bytes IS 'Size of the dropped versions before dedup.';
COMMENT ON COLUMN pruned_ranges.rule_set_seq IS 'retention_rule_sets.source_seq that allowed the prune.';
CREATE INDEX pr_dir ON pruned_ranges (ref_id, parent_id, from_seq);

CREATE TABLE retention_progress (
  repo_id       smallint PRIMARY KEY,
  last_seq      bigint   NOT NULL DEFAULT 0,
  last_sweep_at timestamptz
);
COMMENT ON TABLE  retention_progress IS 'Prune job cursor per repo (6.13, v0.2). Always empty in v0.1.';
COMMENT ON COLUMN retention_progress.last_seq IS 'Changesets up to here already examined (incremental candidates).';
COMMENT ON COLUMN retention_progress.last_sweep_at IS 'Last full sweep for keep_days rules.';

CREATE TABLE leases (
  name    text        PRIMARY KEY,
  holder  text        NOT NULL,
  until   timestamptz NOT NULL,
  version bigint      NOT NULL DEFAULT 0
);
COMMENT ON TABLE leases IS 'Background job leases for multiple humd instances (6.8): webhook:<hook_id>, bridge:<job_id>, gc:idempotency, retention-prune (v0.2) ... Holder must renew before until.';

-- ---------------------------------------------------------------------------
-- Seed rows
-- ---------------------------------------------------------------------------

-- main line, empty (head_seq 0, head_hash = 32 zero bytes).
INSERT INTO refs (ref_id, name, kind, head_seq, head_hash)
VALUES (1, 'main', 1, 0, decode(repeat('00', 32), 'hex'));

-- Root directory; every top-level repo directory has parent_id = this row.
INSERT INTO paths (path, is_dir, parent_id, name, name_fold, depth)
VALUES ('/', true, NULL, '', '', 0);

-- Empty audit chain.
INSERT INTO audit_chain_head (one, id, hash)
VALUES (true, 0, decode(repeat('00', 32), 'hex'));

-- +goose Down

DROP TABLE IF EXISTS leases;
DROP TABLE IF EXISTS retention_progress;
DROP TABLE IF EXISTS pruned_ranges;
DROP TABLE IF EXISTS retention_rules;
DROP TABLE IF EXISTS retention_rule_sets;
DROP TABLE IF EXISTS bridge_jobs;
DROP TABLE IF EXISTS export_trees;
DROP TABLE IF EXISTS git_commits;
DROP TABLE IF EXISTS git_map;
DROP TABLE IF EXISTS repos;
DROP TABLE IF EXISTS merge_rules;
DROP TABLE IF EXISTS webhooks;
DROP TABLE IF EXISTS outbox;
DROP TABLE IF EXISTS audit_chain_head;
DROP TABLE IF EXISTS audit_log;
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS access_keys;
DROP TABLE IF EXISTS draft_conflicts;
DROP TABLE IF EXISTS draft_file_revs;
DROP TABLE IF EXISTS draft_revisions;
DROP TABLE IF EXISTS draft_files;
DROP TABLE IF EXISTS draft_scopes;
DROP TABLE IF EXISTS drafts;
DROP TABLE IF EXISTS uploads;
DROP TABLE IF EXISTS blobs;
DROP TABLE IF EXISTS dir_versions;
DROP TABLE IF EXISTS path_versions;
DROP TABLE IF EXISTS paths;
DROP TABLE IF EXISTS changeset_files;
DROP TABLE IF EXISTS changesets;
DROP TABLE IF EXISTS refs;

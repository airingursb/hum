-- hum migration 0004: confidentiality levels (13.2, 13.4, 20 v0.2; #130).
--
-- Levels themselves (how many, their names, conceal, storage) are deployment
-- config (HUM_LEVELS_FILE, 13.4); the database only stores level ids.
-- This migration adds:
--   * policy_sets / policy_rules: /<repo>/.hum/policy.yaml compiled at merge
--     time, one set per merge that changes it (like retention_rule_sets).
--     Named policy_rules, not acl_rules (13.2): v0.2 has no principals or
--     permission bits (DECISIONS D43).
--   * policy_head: one row bumped by every merge that changes a compiled
--     policy. Each request compares it with the in-memory snapshot (13.3).
--   * levels_used: level ids ever written to blobs, so humd can refuse a level
--     config that lacks one without scanning blobs at startup.
--   * reclassify_jobs: backfill of history and drafts after a level change.
--   * repos.export_max_level: highest level a git export of the repo may
--     contain (22, DECISIONS D43).
-- blobs, uploads and access_keys get no new columns; only their comments
-- change, because the reserved level columns are used from now on.

-- +goose Up

CREATE TABLE policy_sets (
  repo_id       smallint    NOT NULL,
  source_seq    bigint      NOT NULL,
  default_level smallint,
  rule_count    int         NOT NULL,
  file_sha256   bytea,
  created_at    timestamptz NOT NULL,
  PRIMARY KEY (repo_id, source_seq)
);
COMMENT ON TABLE  policy_sets IS 'One row each time <repo>/.hum/policy.yaml is merged with a different compiled result (13.2). Decisions use only the newest set per repo (13.3: current rules); older sets are kept for audit and for computing which prefixes changed level.';
COMMENT ON COLUMN policy_sets.repo_id IS 'References repos.repo_id.';
COMMENT ON COLUMN policy_sets.source_seq IS 'main seq whose .hum/policy.yaml produced this set.';
COMMENT ON COLUMN policy_sets.default_level IS 'Repo-wide level (classification: at the top of the file). NULL = deployment default.';
COMMENT ON COLUMN policy_sets.rule_count IS 'Rows in policy_rules for this set. 0 with a NULL default_level = policy file removed.';
COMMENT ON COLUMN policy_sets.file_sha256 IS 'Content hash of the policy file at source_seq; NULL when the file was removed.';

CREATE TABLE policy_rules (
  repo_id      smallint NOT NULL,
  source_seq   bigint   NOT NULL,
  ord          int      NOT NULL,
  prefix       text     NOT NULL,
  level        smallint,
  agent_read   smallint NOT NULL DEFAULT 1,
  agent_labels jsonb,
  PRIMARY KEY (repo_id, source_seq, ord),
  CHECK (agent_read IN (1, 2, 3)),
  CHECK (agent_read <> 2 OR agent_labels IS NOT NULL)
);
COMMENT ON TABLE  policy_rules IS 'Compiled rules of one policy set (13.2). The longest matching prefix decides a path''s level and agent condition; a child prefix may not have a lower level than its parent.';
COMMENT ON COLUMN policy_rules.source_seq IS 'policy_sets.source_seq of the set this rule belongs to.';
COMMENT ON COLUMN policy_rules.prefix IS 'Absolute directory prefix ending with /, e.g. /kb/meetings/. No wildcards in v0.2.';
COMMENT ON COLUMN policy_rules.level IS 'Level id from the deployment level config. NULL = inherit from the next shorter prefix, then the repo default, then the deployment default.';
COMMENT ON COLUMN policy_rules.agent_read IS 'Session keys only (13.3): 1 allow, 2 only keys whose labels contain agent_labels, 3 deny.';
COMMENT ON COLUMN policy_rules.agent_labels IS 'String-to-string labels a session key must carry when agent_read = 2.';

CREATE TABLE policy_head (
  one        boolean     PRIMARY KEY DEFAULT true CHECK (one),
  version    bigint      NOT NULL,
  updated_at timestamptz NOT NULL
);
COMMENT ON TABLE  policy_head IS 'Single row bumped in the merge transaction that changes any compiled policy (13.3). Every request compares version with its in-memory snapshot and reloads when they differ; a merge aborts with REF_MOVED when it moved since its precheck.';
COMMENT ON COLUMN policy_head.version IS 'main seq of the newest policy change; 0 = no policy merged yet.';
INSERT INTO policy_head (one, version, updated_at) VALUES (true, 0, now());

CREATE TABLE levels_used (
  level      smallint    PRIMARY KEY,
  first_used timestamptz NOT NULL
);
COMMENT ON TABLE  levels_used IS 'Level ids that have ever been written to blobs (13.4). humd refuses to start when its level config lacks one of them. Filled once from blobs by migration 0004, then on the first write of each level.';
INSERT INTO levels_used (level, first_used)
  SELECT DISTINCT level, now() FROM blobs;

CREATE TABLE reclassify_jobs (
  job_id      text        PRIMARY KEY,
  prefix      text        NOT NULL,
  from_level  smallint    NOT NULL,
  to_level    smallint    NOT NULL,
  source_seq  bigint      NOT NULL,
  state       smallint    NOT NULL,
  phase       smallint    NOT NULL DEFAULT 1,
  cursor_path bigint      NOT NULL DEFAULT 0,
  copied      bigint      NOT NULL DEFAULT 0,
  skipped     bigint      NOT NULL DEFAULT 0,
  last_error  text,
  created_at  timestamptz NOT NULL,
  finished_at timestamptz
);
COMMENT ON TABLE  reclassify_jobs IS 'Backfill after a level change (13.4): copy every historical and draft blob under prefix to to_level. One row per changed prefix per policy change, created in the merge transaction; the worker holds the reclassify lease while running.';
COMMENT ON COLUMN reclassify_jobs.job_id IS 'j_ + ULID.';
COMMENT ON COLUMN reclassify_jobs.prefix IS 'Absolute directory prefix whose effective level changed.';
COMMENT ON COLUMN reclassify_jobs.source_seq IS 'main seq of the policy change that created the job.';
COMMENT ON COLUMN reclassify_jobs.state IS '1 pending, 2 running, 3 done, 4 superseded by a newer job on the same prefix, 5 failed.';
COMMENT ON COLUMN reclassify_jobs.phase IS '1 path_versions on every line, 2 drafts and uploads.';
COMMENT ON COLUMN reclassify_jobs.cursor_path IS 'Last paths.path_id finished in the current phase; the job resumes after it.';
COMMENT ON COLUMN reclassify_jobs.skipped IS 'Blobs not copied: already at to_level, reclaimed or purged (13.11: reclaimed versions are not moved).';
CREATE INDEX reclassify_open ON reclassify_jobs (state, created_at) WHERE state IN (1, 2);
CREATE INDEX reclassify_prefix ON reclassify_jobs (prefix, source_seq);

ALTER TABLE repos ADD COLUMN export_max_level smallint;
COMMENT ON COLUMN repos.export_max_level IS 'Highest level a git export of this repo may contain; an export is refused while any exported path is above it (22, DECISIONS D43). NULL = deployment default.';

COMMENT ON COLUMN access_keys.max_level IS 'Highest confidentiality level the key may read or write (13.4). Enforced from migration 0004; existing keys keep 1.';
COMMENT ON COLUMN blobs.level IS 'Confidentiality level id from the deployment level config (13.4). One row per level a content is stored at; no dedup across levels.';
COMMENT ON COLUMN uploads.staging_key IS 'Object storage key staging/l{level}/{draft_id}/{upload_id}; level = highest level in the draft scope (13.4). Keys written before levels were enforced have no level segment.';

-- +goose Down
-- Safe only while no row with a level other than 1 has been written (blobs,
-- policy_rules, access_keys.max_level) and no staging key carries a level
-- segment; after that, rolling back loses which copy belongs to which level.
COMMENT ON COLUMN uploads.staging_key IS 'Object storage key staging/{draft_id}/{upload_id}.';
COMMENT ON COLUMN blobs.level IS 'Confidentiality level: 0 public, 1 internal, 2 restricted. v0.1 writes 1 for everything (levels are after v0.1, 13.4).';
COMMENT ON COLUMN access_keys.max_level IS 'Reserved: highest confidentiality level (13.4). Not enforced in v0.1.';
ALTER TABLE repos DROP COLUMN IF EXISTS export_max_level;
DROP TABLE IF EXISTS reclassify_jobs;
DROP TABLE IF EXISTS levels_used;
DROP TABLE IF EXISTS policy_head;
DROP TABLE IF EXISTS policy_rules;
DROP TABLE IF EXISTS policy_sets;

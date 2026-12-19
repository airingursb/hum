-- hum migration 0003: state for the v0.2 retention prune job (6.13, #125).
--
-- 0001 created pruned_ranges and retention_progress ahead of time (D32).
-- Running the job needs three more things:
--   * retention_queue: paths to (re)visit and when. Without it, a version
--     kept only by HUM_RETENTION_MIN_AGE or keep_days is never looked at
--     again once its path stops being written, and tightening a rule has no
--     effect on paths nobody writes any more (proposal G2, Q3, Q4).
--   * retention_progress: the cursor of the sweep that enqueues every path a
--     new rule set matches, so it can run in batches and resume.
--   * repos: a per-repo hold for the migration rollback window (12.9) and
--     for an admin hold while a misconfigured rule is being fixed (G8, Q7).
-- No index on the content hash columns of the draft tables or uploads: the
-- reference check starts from drafts by state (proposal 3c).
-- retention_progress.last_sweep_at stays; the queue replaces the daily
-- sweep, and dropping the column would only cost another migration.

-- +goose Up

CREATE TABLE retention_queue (
  repo_id  smallint    NOT NULL,
  path_id  bigint      NOT NULL,
  due_at   timestamptz NOT NULL,
  reason   smallint    NOT NULL,
  PRIMARY KEY (repo_id, path_id)
);
COMMENT ON TABLE  retention_queue IS 'Prune job work list (6.13, v0.2). One row per retention-limited path that may have prunable versions now or at due_at. Filled by the enqueue pass from changeset_files and from rule set changes; each prune batch deletes the row or moves due_at to when the next kept version expires. Exported with retention_progress in the same backup snapshot.';
COMMENT ON COLUMN retention_queue.repo_id IS 'References repos.repo_id.';
COMMENT ON COLUMN retention_queue.path_id IS 'References paths.path_id (a file, not a directory).';
COMMENT ON COLUMN retention_queue.due_at IS 'Not before this time; compared with the job''s run time, not now().';
COMMENT ON COLUMN retention_queue.reason IS '1 changed (incremental), 2 timer (min age / keep_days), 3 rule set changed, 4 kept for a protected version (re-check later).';
CREATE INDEX retention_queue_due ON retention_queue (repo_id, due_at);

ALTER TABLE retention_progress
  ADD COLUMN swept_rule_set_seq bigint NOT NULL DEFAULT 0,
  ADD COLUMN sweep_target_seq   bigint,
  ADD COLUMN sweep_after_id     bigint;
COMMENT ON COLUMN retention_progress.swept_rule_set_seq IS 'Newest retention_rule_sets.source_seq whose matching paths were all enqueued (rule change sweep, G2).';
COMMENT ON COLUMN retention_progress.sweep_target_seq IS 'Rule set the sweep in progress enqueues for; NULL when no sweep is running.';
COMMENT ON COLUMN retention_progress.sweep_after_id IS 'Cursor of the sweep in progress: last paths.path_id read. The sweep reads the repo''s file paths in path_id order (primary key); it only has to visit each path once, the order has no meaning. NULL = start from the first path.';

ALTER TABLE repos
  ADD COLUMN retention_hold_until  timestamptz,
  ADD COLUMN retention_hold_reason text;
COMMENT ON COLUMN repos.retention_hold_until IS 'Prune and reclaim skip this repo until then: migration rollback window (12.9) or an admin hold while a misconfigured rule is fixed (6.13). NULL = not held.';
COMMENT ON COLUMN repos.retention_hold_reason IS 'Why the hold was set, shown by GET /admin/retention.';

-- +goose Down
ALTER TABLE repos
  DROP COLUMN IF EXISTS retention_hold_reason,
  DROP COLUMN IF EXISTS retention_hold_until;
ALTER TABLE retention_progress
  DROP COLUMN IF EXISTS sweep_after_id,
  DROP COLUMN IF EXISTS sweep_target_seq,
  DROP COLUMN IF EXISTS swept_rule_set_seq;
DROP TABLE IF EXISTS retention_queue;

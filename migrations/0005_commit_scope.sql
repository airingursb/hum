-- hum migration 0005: temporary drafts of POST /commit (7.8, 20 v0.2; #84).
--
-- POST /commit opens a temporary draft (drafts.kind = 2), writes the changes
-- and merges it, as three transactions under one Idempotency-Key. If humd
-- stops between them, the client retries with the same key and must find the
-- same temporary draft instead of opening a second one. This migration adds:
--   * drafts.commit_scope: idempotency_keys.scope_hash of the /commit request
--     that opened the draft;
--   * drafts_commit_scope: at most one temporary draft per scope.
-- drafts.kind already exists (0001); only its comment changes, because value
-- 2 is used from now on.

-- +goose Up

ALTER TABLE drafts ADD COLUMN commit_scope bytea;
COMMENT ON COLUMN drafts.commit_scope IS 'idempotency_keys.scope_hash of the POST /commit request that opened this temporary draft (kind = 2). A retry with the same key finds the draft by it. NULL for normal drafts and for /commit calls without an idempotency record. Not a foreign key: the idempotency row expires before the draft does.';
COMMENT ON COLUMN drafts.kind IS '1 normal, 2 temporary draft opened by POST /commit (7.8): title is the commit message, scope is the paths of the changes. Lists by state leave out kind 2 in terminal states unless asked for.';
CREATE UNIQUE INDEX drafts_commit_scope ON drafts (commit_scope) WHERE kind = 2;

-- +goose Down
DROP INDEX IF EXISTS drafts_commit_scope;
ALTER TABLE drafts DROP COLUMN IF EXISTS commit_scope;
COMMENT ON COLUMN drafts.kind IS '1 normal, 2 temporary draft created by POST /commit (reserved, after v0.1).';

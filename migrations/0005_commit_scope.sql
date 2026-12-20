-- hum migration 0005: temporary drafts of POST /commit (7.8, 20 v0.2; #84).
--
-- Numbering: PR #201 (0005_green_line) also uses 0005. If #201 merges first,
-- rename this file to 0006_commit_scope.sql (and MigrateUpTo(…, 5) in
-- internal/store/migrate_commit_test.go to 6) before merging.
--
-- POST /commit opens a temporary draft (drafts.kind = 2), writes the changes
-- and merges it, as three transactions under one Idempotency-Key. If humd
-- stops between them, the client retries with the same key and must find the
-- same temporary draft instead of opening a second one. This migration adds:
--   * drafts.commit_scope: idempotency_keys.scope_hash of the /commit request
--     whose commit is in flight on the draft;
--   * drafts.commit_request: sha256 of that request, so a later request that
--     reuses the key with another body (after the idempotency record expired
--     or was released) does not resume the old draft;
--   * drafts_commit_scope: at most one temporary draft per scope.
-- Both columns are set only while the commit is in flight and cleared in the
-- transaction that takes the draft out of it (merged, unchanged, conflicted,
-- abandoned, expired). drafts.kind already exists (0001); only its comment
-- changes, because value 2 is used from now on.

-- +goose Up

ALTER TABLE drafts ADD COLUMN commit_scope bytea;
COMMENT ON COLUMN drafts.commit_scope IS 'idempotency_keys.scope_hash of the POST /commit request whose commit is in flight on this temporary draft (kind = 2). A retry with the same key finds the draft by it. Cleared when the draft leaves the commit (merged, unchanged, conflicted, abandoned, expired). NULL for normal drafts and for /commit calls without an idempotency record. Not a foreign key: the idempotency row expires before the draft does.';
ALTER TABLE drafts ADD COLUMN commit_request bytea;
COMMENT ON COLUMN drafts.commit_request IS 'sha256 of the canonical POST /commit request whose commit is in flight on this temporary draft; a request with the same key and another hash does not resume it. Non-NULL marks the draft as in flight: it is not listed, not shown as an active change and its expiry sends no event. Cleared with commit_scope.';
COMMENT ON COLUMN drafts.kind IS '1 normal, 2 temporary draft opened by POST /commit (7.8): title is the commit message, scope is the paths of the changes. Lists by state leave out kind 2 in terminal states unless asked for.';
CREATE UNIQUE INDEX drafts_commit_scope ON drafts (commit_scope) WHERE kind = 2;

-- +goose Down
-- Rows with kind = 2 stay as they are (state, title, scope, files); after
-- the downgrade they read as normal drafts: an in-flight one is open and
-- listed, and only expires after 14 days like any open draft.
DROP INDEX IF EXISTS drafts_commit_scope;
ALTER TABLE drafts DROP COLUMN IF EXISTS commit_request;
ALTER TABLE drafts DROP COLUMN IF EXISTS commit_scope;
COMMENT ON COLUMN drafts.kind IS '1 normal, 2 temporary draft created by POST /commit (reserved, after v0.1).';

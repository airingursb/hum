-- hum migration 0006: POST /commit (7.8, 20 v0.2; #84, DECISIONS D45).
--
-- POST /commit opens a temporary draft (drafts.kind = 2, reserved since
-- 0001), writes and merges it under one Idempotency-Key. Each step keeps
-- its own transaction, so humd can stop between them; commit_scope ties the
-- temporary draft to the key (idempotency_keys.scope_hash) so that a retry
-- finds the draft it already opened instead of opening another one.
--
-- Numbered after 0005 (green line, #201): goose applies files in order and
-- refuses a lower number later, so 0005 must land first or the two swap
-- numbers.

-- +goose Up
ALTER TABLE drafts ADD COLUMN commit_scope bytea;
ALTER TABLE drafts ADD CONSTRAINT drafts_commit_scope_kind
  CHECK (commit_scope IS NULL OR kind = 2);
CREATE UNIQUE INDEX drafts_commit_scope ON drafts (commit_scope) WHERE kind = 2;

COMMENT ON COLUMN drafts.kind IS '1 normal (POST /drafts), 2 temporary draft of POST /commit (7.8, D45).';
COMMENT ON COLUMN drafts.commit_scope IS 'kind = 2 only: idempotency_keys.scope_hash of the POST /commit that opened the draft; a retry with the same key finds the draft by it (D45). Cleared when the key is used again after its record expired.';

-- +goose Down
-- Temporary drafts stay as kind = 2 rows (0001 already allows them); only
-- the link to their Idempotency-Key goes.
DROP INDEX drafts_commit_scope;
ALTER TABLE drafts DROP CONSTRAINT drafts_commit_scope_kind;
ALTER TABLE drafts DROP COLUMN commit_scope;
COMMENT ON COLUMN drafts.kind IS '1 normal, 2 temporary draft created by POST /commit (reserved, after v0.1).';

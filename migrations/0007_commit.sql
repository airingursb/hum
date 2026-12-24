-- hum migration 0007: POST /commit (7.8, 20 v0.2; #84, DECISIONS D45).
--
-- POST /commit opens a temporary draft (drafts.kind = 2, reserved since
-- 0001), writes and merges it under one Idempotency-Key. Each step keeps
-- its own transaction, so humd can stop between them; commit_scope ties the
-- temporary draft to the key (idempotency_keys.scope_hash) so that a retry
-- finds the draft it already opened instead of opening another one, and
-- commit_request (sha256 of the request) keeps a later request that reuses
-- the key with another body from going on with that draft.
--
-- Both columns are set only while the commit is in flight on the draft, and
-- only together: a commit without an idempotency record (core called
-- directly; the API always has one) has no key to resume by, so its
-- temporary draft is never in flight and stays writable by its owner. They
-- are cleared in the transaction that takes the draft out of it: merged,
-- unchanged, conflicted (kept or abandoned), abandoned after a final error,
-- expired, or abandoned or restored by hand. A conflicted draft that was
-- kept is then an ordinary draft of its owner; reusing the key later never
-- reaches it.
--
-- Comes after the green line (0005, #201) and the purges table (0006, #256),
-- which merged first: goose applies files in order and refuses a lower
-- number that shows up later (D45).

-- +goose Up
ALTER TABLE drafts ADD COLUMN commit_scope bytea;
ALTER TABLE drafts ADD COLUMN commit_request bytea;
ALTER TABLE drafts ADD CONSTRAINT drafts_commit_scope_kind
  CHECK ((kind = 2 OR (commit_scope IS NULL AND commit_request IS NULL))
     AND (commit_scope IS NULL) = (commit_request IS NULL));
CREATE UNIQUE INDEX drafts_commit_scope ON drafts (commit_scope) WHERE kind = 2;

COMMENT ON COLUMN drafts.kind IS '1 normal (POST /drafts), 2 temporary draft of POST /commit (7.8, D45).';
COMMENT ON COLUMN drafts.commit_scope IS 'kind = 2 only: idempotency_keys.scope_hash of the POST /commit whose commit is in flight on the draft; a retry with the same key finds the draft by it (D45). NULL when the request had no idempotency record; set only together with commit_request. Cleared in the transaction that takes the draft out of the commit (merged, unchanged, conflicted, abandoned, expired, restored).';
COMMENT ON COLUMN drafts.commit_request IS 'kind = 2 only: sha256 of the POST /commit request whose commit is in flight on the draft (D45). Non-NULL marks the draft as in flight: only that commit writes it (other draft writes answer FROZEN), it is not an active change and its expiry sends no event. Set only together with commit_scope, so a commit without an idempotency record never leaves a draft in flight. A request with the same key and another hash does not go on with the draft: it is abandoned and a new one opened. Cleared with commit_scope.';

-- +goose Down
-- Temporary drafts stay as kind = 2 rows (0001 already allows them); only
-- the link to their Idempotency-Key and request goes.
DROP INDEX drafts_commit_scope;
ALTER TABLE drafts DROP CONSTRAINT drafts_commit_scope_kind;
ALTER TABLE drafts DROP COLUMN commit_request;
ALTER TABLE drafts DROP COLUMN commit_scope;
COMMENT ON COLUMN drafts.kind IS '1 normal, 2 temporary draft created by POST /commit (reserved, after v0.1).';

-- hum migration 0006: hard delete of content (13.9, POST /admin/purge).
--
-- 0001 already has blobs.purged_at (reserved, always NULL so far). Purge
-- sets it on every blobs row of the content, at every level, and leaves the
-- rows there: size and git sha1 stay, so export can still compute the old
-- git commit ids (12.4) and the change log and its hash chain do not change.
--
-- What 0001 cannot hold is the record itself: who purged, why, under which
-- audit entry (the record number reads answer with, 410 PURGED), and
-- whether the objects are gone yet. Deleting objects cannot happen inside a
-- PostgreSQL transaction, so a purge is two steps: the transaction that
-- marks the rows and writes this row (state 1), then the object deletes,
-- then a second transaction that sets state 2. A process killed in between
-- leaves state 1, and the next purge of the same content (a retry, or any
-- admin) deletes the objects again and finishes it.
--
-- One row per sha256, whatever the level: content is addressed by hash,
-- and a purged hash is refused at every level from then on (uploads,
-- writes, merges and imports answer 410 PURGED), so it is never stored
-- again.
--
-- Additive only: a new table, no change to existing
-- columns. An older binary does not read it; on such a binary a purged file
-- reads as a missing object (503), never as its old content, because the
-- objects are deleted.

-- +goose Up
CREATE TABLE purges (
  sha256      bytea       PRIMARY KEY,
  audit_id    bigint      NOT NULL,
  purged_at   timestamptz NOT NULL,
  principal   text        NOT NULL,
  key_id      text,
  reason      text        NOT NULL,
  size        bigint      NOT NULL,
  git_sha1    bytea       NOT NULL,
  state       smallint    NOT NULL,
  done_at     timestamptz,
  report      jsonb
);
COMMENT ON TABLE  purges IS 'Content removed by POST /admin/purge (13.9): one row per sha256. blobs rows of the hash keep size and git sha1 with purged_at set; the objects are deleted. Reads of a version that names the hash answer 410 PURGED with purged_at and audit_id; writes of it are refused.';
COMMENT ON COLUMN purges.audit_id IS 'audit_log.id of the blob.purge entry: the record number reads and the API report.';
COMMENT ON COLUMN purges.principal IS 'Who purged (from the key).';
COMMENT ON COLUMN purges.key_id IS 'access_keys.key_id of the key that purged.';
COMMENT ON COLUMN purges.reason IS 'Why, as given by the admin (required, at most 500 characters).';
COMMENT ON COLUMN purges.state IS '1 marked: blobs rows carry purged_at, objects may still exist; 2 done: every object key hum can name for the hash was deleted.';
COMMENT ON COLUMN purges.done_at IS 'When state became 2.';
COMMENT ON COLUMN purges.report IS 'What the object step deleted: object, version and bundle counts and keys. Never content.';

-- +goose Down
DROP TABLE IF EXISTS purges;

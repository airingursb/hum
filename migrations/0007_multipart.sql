-- hum migration 0007: multipart uploads into the draft staging area (7.3
-- step 2, 6.5, 20 v0.2; #85, #181; DECISIONS D46).
--
-- Numbering: open PRs claim 0005 (#201, green line) and 0006 (#203, POST
-- /commit). Those must be merged before this one. goose refuses to apply a
-- lower version after a higher one (missing migrations), so a database that
-- ran 0007 first could not take 0005 and 0006 later; if this lands first,
-- renumber it instead.
--
-- Files over 100 MB, up to 2 GiB, are sent by the client straight to object
-- storage in parts (S3 multipart, or FSStore's equivalent); humd joins them
-- and reads the result back once to check size and SHA-256 before the
-- upload may be used. The uploads table already has what this needs except
-- three columns:
--   * part_size: the plan the parts were signed with. Part count follows
--     from size and part_size, so it is not stored; a later change of
--     HUM_UPLOAD_PART_SIZE must not change the plan of an upload in flight.
--   * verified_at: when the read-back succeeded (state 3).
--   * void_reason: why an upload is void (state 5), shown by GET
--     /drafts/{id}/uploads/{upload}.
-- multipart_id (reserved in 0001) now holds the backend upload id, the
-- states 1 receiving and 2 received are used, and expires_at of a receiving
-- upload is the end of its session (24 hours). Part ETags are not stored:
-- the backend's part list is the source (#181 3c). The background
-- verification takes the lease upload-verify:<upload_id> in leases and
-- finds work through uploads_gc (state, expires_at); no new index.

-- +goose Up

ALTER TABLE uploads
  ADD COLUMN part_size   bigint,
  ADD COLUMN verified_at timestamptz,
  ADD COLUMN void_reason text,
  ADD CONSTRAINT uploads_part_size_check CHECK (part_size > 0),
  ADD CONSTRAINT uploads_void_reason_check CHECK (void_reason IN
    ('hash_mismatch', 'too_short', 'too_long', 'aborted', 'expired', 'draft_closed'));

COMMENT ON TABLE  uploads IS 'Per-draft upload staging (6.5, 7.3). Content is archived into blobs only when a change attaches it to a path. Up to 100 MB by a single PUT (state 3 at once); above that, up to 2 GiB, as a multipart upload sent straight to object storage (states 1, 2, then 3 or 5; D46).';
COMMENT ON COLUMN uploads.state IS '1 receiving (multipart parts being sent), 2 received (parts joined, waiting for read-back), 3 verified, 4 attached to a path, 5 void (see void_reason).';
COMMENT ON COLUMN uploads.multipart_id IS 'Backend multipart upload id (S3 UploadId or FSStore id) while the upload is in state 1; NULL for single PUT uploads.';
COMMENT ON COLUMN uploads.expires_at IS 'State 1: end of the multipart session (24 hours); not completed by then, the upload becomes void (expired). From state 3 (set to 7 days after verification, as for a PUT): unattached uploads become collectable after this (garbage collection is v0.3).';
COMMENT ON COLUMN uploads.part_size IS 'Multipart: bytes per part the parts were signed for; every part but the last has this size. NULL for single PUT uploads.';
COMMENT ON COLUMN uploads.verified_at IS 'When size and SHA-256 were checked (state 3 from then on).';
COMMENT ON COLUMN uploads.void_reason IS 'State 5 only: hash_mismatch, too_short, too_long (read-back found other content), aborted (DELETE), expired (not completed before expires_at), draft_closed.';

-- +goose Down
-- Refused while multipart uploads are in flight: code before 0007 does not
-- know them, so their parts would stay in object storage with nothing to
-- complete, verify or abort them.
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM uploads WHERE part_size IS NOT NULL AND state IN (1, 2)) THEN
    RAISE EXCEPTION 'migration 0007 down refused: multipart uploads are in flight (uploads in state 1 or 2 with part_size); abort or finish them first';
  END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE uploads
  DROP CONSTRAINT IF EXISTS uploads_void_reason_check,
  DROP CONSTRAINT IF EXISTS uploads_part_size_check,
  DROP COLUMN IF EXISTS void_reason,
  DROP COLUMN IF EXISTS verified_at,
  DROP COLUMN IF EXISTS part_size;
COMMENT ON TABLE  uploads IS 'Per-draft upload staging (6.5, 7.3). Content is archived into blobs only when a change attaches it to a path. v0.1 never deletes staging (no GC).';
COMMENT ON COLUMN uploads.state IS '1 receiving, 2 received, 3 verified, 4 attached to a path, 5 void (hash mismatch or expired).';
COMMENT ON COLUMN uploads.multipart_id IS 'Reserved: S3 multipart id for uploads over 100 MB (after v0.1).';
COMMENT ON COLUMN uploads.expires_at IS 'Unattached uploads become collectable after this (suggested 7 days grace; GC is after v0.1).';

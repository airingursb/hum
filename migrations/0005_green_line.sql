-- hum migration 0005: green line and verification evidence (6.3, 6.6, 7.10,
-- 14.6, 14.7, 20 v0.2; DECISIONS D44).
--
-- 0001 left both tables out (D25). This migration adds them with the
-- columns of 6.3 and 6.6, plus CHECK constraints:
--   * pointers: named pointers at one version of a line, one set per repo
--     (repo_id). v0.2 writes only the green line main-green (kind 1,
--     forward only): every repo has its own, moved by the green-advance
--     job from that repo's green_checks, so one repo's red CI does not hold
--     back the others (14.2, D44). Tags (kind 2) come later. No row is
--     seeded: a repo's main-green does not exist until the job first moves
--     it, and reading it before then is an error, never a silent fallback
--     to main (8.1).
--   * attestations: one row per reported check result, bound to a draft
--     revision and its base (subject_kind 1) or to a main version
--     (subject_kind 2), and to the repo every watch entry lies in (repo_id),
--     so two repos may use the same check name. Rows are never updated or
--     deleted. Evidence on an
--     older revision stops counting by a query rule, not by a write: it
--     counts only while draft_rev is the draft's current revision (a rebase
--     is a new revision too, so a moved base is covered), see D44.

-- +goose Up

CREATE TABLE pointers (
  repo_id   smallint    NOT NULL,
  name      text        NOT NULL,
  kind      smallint    NOT NULL,
  ref_id    smallint    NOT NULL,
  seq       bigint      NOT NULL,
  version   bigint      NOT NULL DEFAULT 0,
  moved_by  text        NOT NULL,
  reason    jsonb,
  moved_at  timestamptz NOT NULL,
  PRIMARY KEY (repo_id, name),
  CHECK (kind IN (1, 2)),
  CHECK (seq >= 1),
  CHECK (kind <> 1 OR name = 'main-green'),
  CHECK (kind <> 2 OR name LIKE 'tag/_%')
);
COMMENT ON TABLE  pointers IS 'Named pointers at one version of a line (6.3), per repo: each repo''s green line main-green (kind 1) and, later, tags (kind 2). They are not lines and have no changesets. No row until the green-advance job first moves a repo''s main-green; reading it before that is an error (8.1, D44).';
COMMENT ON COLUMN pointers.repo_id IS 'Repo the pointer belongs to (repos.repo_id): the green line is computed from that repo''s .hum/review.yaml and its evidence only (14.2, D44).';
COMMENT ON COLUMN pointers.name IS '''main-green'' or ''tag/<name>'', unique within the repo. Whether tags are per repo or global is decided with tags (D44).';
COMMENT ON COLUMN pointers.kind IS '1 green line (only moves forward), 2 tag (never moves; reserved, not written in v0.2).';
COMMENT ON COLUMN pointers.ref_id IS 'References refs.ref_id; main for main-green.';
COMMENT ON COLUMN pointers.seq IS 'Version of that line the pointer names. For kind 1 every update must raise it.';
COMMENT ON COLUMN pointers.version IS 'CAS counter: UPDATE ... WHERE version = <read value>, so two advance runs cannot both move the pointer (7.10, 14.7). Independent of refs.version.';
COMMENT ON COLUMN pointers.moved_by IS 'Who moved it: the job principal (app:humd) for main-green, the only writer (D44: no manual move, not even by an admin).';
COMMENT ON COLUMN pointers.reason IS '{"attestations": ["at_..."]}: the evidence the move relied on, one per required check (7.10 step 3).';
CREATE INDEX pointers_target ON pointers (ref_id, seq);

CREATE TABLE attestations (
  attestation_id text        PRIMARY KEY,
  subject_kind   smallint    NOT NULL,
  repo_id        smallint    NOT NULL,
  draft_id       text,
  draft_rev      int,
  ref_id         smallint    NOT NULL,
  base_seq       bigint      NOT NULL,
  check_name     text        NOT NULL,
  watch_prefixes text[]      NOT NULL,
  status         smallint    NOT NULL,
  view_hash      bytea,
  reporter       text        NOT NULL,
  key_id         text        NOT NULL,
  self_reported  boolean     NOT NULL,
  url            text,
  summary        text,
  created_at     timestamptz NOT NULL,
  CHECK (subject_kind IN (1, 2, 3)),
  CHECK ((subject_kind = 2) = (draft_id IS NULL)),
  CHECK ((draft_id IS NULL) = (draft_rev IS NULL)),
  CHECK (draft_rev >= 1),
  CHECK (base_seq >= 0),
  CHECK (status IN (1, 2, 3, 4)),
  CHECK (check_name <> ''),
  CHECK (cardinality(watch_prefixes) >= 1),
  CHECK (view_hash IS NULL OR length(view_hash) = 32)
);
COMMENT ON TABLE  attestations IS 'Verification evidence (6.6, 14.6): one reported check result per row, never updated or deleted. Evidence on a draft counts only while draft_rev is the draft''s current revision; older rows stay as record (D44). Results on a main version are subject_kind 2 rows, not a separate table.';
COMMENT ON COLUMN attestations.attestation_id IS '''at_'' + ULID.';
COMMENT ON COLUMN attestations.subject_kind IS '1 a draft revision (its view), 2 a version of a line (main in v0.2), 3 a merge result (reserved: draft revision merged onto main@base_seq; not accepted in v0.2).';
COMMENT ON COLUMN attestations.repo_id IS 'Repo every watch entry lies in (repos.repo_id), set by the server; watch entries in more than one repo are INVALID_ARGUMENT. A repo''s green line reads only its own rows (D44).';
COMMENT ON COLUMN attestations.draft_id IS 'Set for subject_kind 1 and 3, NULL for 2.';
COMMENT ON COLUMN attestations.draft_rev IS 'Draft revision checked. Set by the reporter; the server rejects a revision the draft does not have.';
COMMENT ON COLUMN attestations.ref_id IS 'Line the base belongs to (main).';
COMMENT ON COLUMN attestations.base_seq IS '1: base_seq of that revision (draft_revisions.base_seq, filled by the server); 2: the checked version; 3: main version merged onto.';
COMMENT ON COLUMN attestations.check_name IS 'Check name as configured, e.g. ci:unit, local:go-test.';
COMMENT ON COLUMN attestations.watch_prefixes IS 'Absolute paths or directory prefixes the check depends on. The green line uses the configured green_checks paths, not these (D44).';
COMMENT ON COLUMN attestations.status IS '1 pass, 2 fail, 3 error (the check did not run to a result), 4 skipped.';
COMMENT ON COLUMN attestations.view_hash IS 'sha256 of the checked content under watch_prefixes (14.6): for every file, its absolute path in UTF-8, one 0x00 byte and its 32-byte content hash, concatenated in byte order of the paths. Verified by the server when given (INVALID_ARGUMENT if it differs). NULL = not given.';
COMMENT ON COLUMN attestations.reporter IS 'Principal of the reporting key (from the caller, never from the request).';
COMMENT ON COLUMN attestations.key_id IS 'Reporting key; it must hold the attest op.';
COMMENT ON COLUMN attestations.self_reported IS 'true when reported with a person or session key (an agent or person ran it locally); false for service and build keys (CI). Set by the server from the key kind (D44).';
COMMENT ON COLUMN attestations.url IS 'Link to the logs or result page; NULL when not given.';
COMMENT ON COLUMN attestations.summary IS 'One-line result, at most 200 characters.';
CREATE INDEX att_draft ON attestations (draft_id, draft_rev);
CREATE INDEX att_ref   ON attestations (repo_id, check_name, ref_id, base_seq) WHERE subject_kind = 2;

-- +goose Down
-- Refused once any main-green has moved or any evidence exists: code before
-- 0005 rejects main-green, so drafts based on it would lose the meaning of
-- their base, and the evidence would be lost with the table.
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pointers) OR EXISTS (SELECT 1 FROM attestations) THEN
    RAISE EXCEPTION 'migration 0005 down refused: pointers or attestations has rows; export them first and empty both tables to roll back';
  END IF;
END
$$;
-- +goose StatementEnd
DROP TABLE IF EXISTS attestations;
DROP TABLE IF EXISTS pointers;

-- hum migration 0008: pause an agent session's writes after repeated rate
-- limits, and `hum key resume` (9.8, 20 v0.2; #83, DECISIONS D47).
--
-- Numbering: 0005, 0006 and 0007 are claimed by open PRs (#201, #203,
-- #207) and must land on main before this file. goose refuses a migration
-- whose version is below one already applied, so if any of them lands
-- after this file, or this file lands first, renumber it to the next free
-- version before merging. A fresh database runs 0001-0004 and then this
-- file without trouble; the gap alone is fine.
--
-- This migration adds:
--   * write_pauses: one row per paused subject. A subject is
--     "session:<principal>/<agent_session>" for a session key that carries
--     an agent session, so a new key for the same session is paused too
--     (15.7 per-turn keys), and "key:<key_id>" otherwise
--     (core.WritePauseSubject). Only session keys are paused; person and
--     service keys are only rate limited (9.8). Pauses do not cascade along
--     the issuer chain.
-- access_keys gets no new column. Per-key rate limits for service keys
-- (proposed as access_keys.rate_limits) wait until there is a way to set
-- them; until then every service key gets the default (D47).

-- +goose Up

CREATE TABLE write_pauses (
  subject    text        PRIMARY KEY,
  key_id     text        NOT NULL,
  reason     text        NOT NULL,
  paused_at  timestamptz NOT NULL,
  resumed_at timestamptz,
  resumed_by text,
  CHECK (subject LIKE 'session:%/%' OR subject LIKE 'key:%'),
  CHECK (reason <> ''),
  CHECK ((resumed_at IS NULL) = (resumed_by IS NULL)),
  CHECK (resumed_at IS NULL OR resumed_at >= paused_at)
);
COMMENT ON TABLE  write_pauses IS 'Write pauses after repeated rate limits (9.8, DECISIONS D47). One row per subject: a row with resumed_at NULL pauses every write, upload and merge of the subject''s keys (429 SESSION_PAUSED); reads go on. Pausing a subject that was resumed overwrites its row; the history is in audit_log (key.pause, key.resume).';
COMMENT ON COLUMN write_pauses.subject IS 'session:<principal>/<agent_session> for a session key with an agent session, else key:<key_id> (core.WritePauseSubject). Authenticate looks it up by this primary key in the same query as the key.';
COMMENT ON COLUMN write_pauses.key_id IS 'The key whose request tipped the subject over (access_keys.key_id). Sent as key_id in SESSION_PAUSED details.';
COMMENT ON COLUMN write_pauses.reason IS 'Why it was paused; v0.2 writes only rate_limited.';
COMMENT ON COLUMN write_pauses.paused_at IS 'When the current (or last) pause began.';
COMMENT ON COLUMN write_pauses.resumed_at IS 'When POST /keys/{key_id}/resume lifted the pause; NULL while paused.';
COMMENT ON COLUMN write_pauses.resumed_by IS 'Principal of the key that lifted the pause; NULL while paused.';

-- +goose Down
-- Dropping the table lifts every pause: paused sessions can write again
-- and are only rate limited, as before 0008. Nothing else depends on it.
DROP TABLE IF EXISTS write_pauses;

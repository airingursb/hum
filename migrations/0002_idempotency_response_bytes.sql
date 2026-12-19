-- hum migration 0002: store idempotent responses as raw bytes.
--
-- 0001 declared idempotency_keys.response as jsonb. jsonb re-serialises the
-- document (keys reordered by length then name, whitespace dropped, duplicate
-- keys removed), so a replay would not return the bytes the first request
-- got. internal/api replays the stored body as-is and promises a
-- byte-identical response (Idempotent-Replayed: true), so the column holds the
-- body exactly as the handler sent it. See docs/DECISIONS.md D37.

-- +goose Up
ALTER TABLE idempotency_keys
  ALTER COLUMN response TYPE bytea USING convert_to(response::text, 'UTF8');
COMMENT ON COLUMN idempotency_keys.response IS 'Stored final result body, byte-exact as the handler sent it (JSON). 2xx and deterministic 4xx only. Not stored: REF_MOVED, IDEM_IN_PROGRESS, RATE_LIMITED, 5xx.';

-- +goose Down
ALTER TABLE idempotency_keys
  ALTER COLUMN response TYPE jsonb USING convert_from(response, 'UTF8')::jsonb;
COMMENT ON COLUMN idempotency_keys.response IS 'Stored final result: 2xx and deterministic 4xx only. Not stored: REF_MOVED, IDEM_IN_PROGRESS, RATE_LIMITED, 5xx.';

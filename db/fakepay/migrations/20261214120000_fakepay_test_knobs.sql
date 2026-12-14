-- +goose Up
-- The test knobs of POST /sessions/{id}/complete and the delivery rules
-- (decided 2026-12-14, docs/api-design.md "Step 5 design" 5.5 (d), (e)),
-- kept on each outbox row so the delivery worker applies them after a
-- restart too:
--   session_id     which session the event is about (to release held-back
--                  events, and for the logs)
--   copies         send_twice: the same event (same ID) delivered this many
--                  times, each answered 2xx
--   sent_copies    how many copies were delivered so far
--   fail_first     fail_first_deliveries: the first n attempts fail without
--                  being sent (a simulated outage), at most 5 so a real
--                  attempt always happens inside the retry window
--   held_until     hold_back_seconds: the event waits for a later event of
--                  its session to be delivered, at most until then
--   deliver_until  the retry window's end: when the event first became due
--                  plus FAKEPAY_RETRY_WINDOW; a failure after it exhausts
--                  the event
--   claimed_at     set by a claim, cleared when its attempt is recorded: an
--                  event claimed but never recorded past its window is
--                  exhausted instead of sent again
-- and on the endpoint:
--   failing_since  when its current run of failed deliveries began (NULL
--                  after a success): disabled once longer than the window
ALTER TABLE fakepay.outbox
ADD COLUMN session_id text REFERENCES fakepay.sessions (id),
ADD COLUMN copies int NOT NULL DEFAULT 1 CHECK (copies BETWEEN 1 AND 5),
ADD COLUMN sent_copies int NOT NULL DEFAULT 0 CHECK (sent_copies >= 0),
ADD COLUMN fail_first int NOT NULL DEFAULT 0 CHECK (fail_first BETWEEN 0 AND 5),
ADD COLUMN held_until timestamptz,
ADD COLUMN deliver_until timestamptz,
ADD COLUMN claimed_at timestamptz;

UPDATE fakepay.outbox
SET
  deliver_until = next_attempt_at + interval '10 minutes';

ALTER TABLE fakepay.outbox
ALTER COLUMN deliver_until
SET NOT NULL;

ALTER TABLE fakepay.endpoints
ADD COLUMN failing_since timestamptz;

CREATE INDEX outbox_held_idx ON fakepay.outbox (session_id)
WHERE
  held_until IS NOT NULL;

-- the expiry job's lookup: open sessions by expiry
CREATE INDEX sessions_open_expiry_idx ON fakepay.sessions (expires_at)
WHERE
  status = 'open';

-- fakepay's own endpoint has the fixed ID 1 (EnsureEndpoint); the sequence
-- never hands it out
SELECT
  setval(
    'fakepay.endpoints_id_seq',
    GREATEST(
      (
        SELECT
          max(id)
        FROM
          fakepay.endpoints
      ),
      1
    )
  );

-- +goose Down
-- IF EXISTS throughout: it also undoes this migration's first draft
-- (held_back), applied to development databases before it was committed.
DROP INDEX IF EXISTS fakepay.sessions_open_expiry_idx;

DROP INDEX IF EXISTS fakepay.outbox_held_idx;

DROP INDEX IF EXISTS fakepay.outbox_held_back_idx;

ALTER TABLE fakepay.endpoints
DROP COLUMN IF EXISTS failing_since;

ALTER TABLE fakepay.outbox
DROP COLUMN IF EXISTS claimed_at,
DROP COLUMN IF EXISTS deliver_until,
DROP COLUMN IF EXISTS held_until,
DROP COLUMN IF EXISTS held_back,
DROP COLUMN IF EXISTS fail_first,
DROP COLUMN IF EXISTS sent_copies,
DROP COLUMN IF EXISTS copies,
DROP COLUMN IF EXISTS session_id;

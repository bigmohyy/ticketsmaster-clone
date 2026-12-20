-- Step 5, build step 5 (decided 2026-12-17, A for all six): giving back the
-- money that couldn't become an order (refund_due_at, build step 4).
--
--   provider_session_id: the provider's session (cs_…), the handle its
--       refund endpoint takes. Saved whenever we learn it, whatever the
--       payment's status: from the session request's answer, and from a
--       webhook event's session_id while still NULL (decision 1).
--   refund_attempts, refund_next_at: the refunds job's backoff (decision
--       3): each claim counts an attempt and pushes refund_next_at, before
--       the provider is called; NULL until the first claim, which is due
--       at refund_due_at.
--   refund_failed_at: the provider refused the refund (a 4xx other than
--       408, 425 and 429), or there is no session to refund (decision 4):
--       the job stops asking, a person must look.
--   A 401 or 403 from the provider (our API key is wrong) changes no
--       column: the refund stays queued with its backoff (follow-up 2,
--       item 2).
--
-- Refunds already owed before this migration have no provider_session_id
-- (it was never saved): the job gives them up (no_provider_session) and
-- the hourly ERROR lists them for a person. On the dev database there are
-- none; in production there was no production yet.
--
-- payments_refunds_owed_idx covers every payment that still owes money
-- back (refund_due_at set, not refunded yet), ordered by when it is due:
-- the job's claim (refund_failed_at NULL) and its overdue check (failed
-- ones too) both read it. It stays small: refunds are rare. Given-up
-- refunds (refund_failed_at set) stay in it on purpose, since the overdue
-- check lists them every hour until a person settles them; if they ever
-- pile up, Phase 2 can narrow it (open-items).

-- +goose Up
ALTER TABLE payments
ADD COLUMN provider_session_id text,
ADD COLUMN refund_attempts int NOT NULL DEFAULT 0 CONSTRAINT payments_refund_attempts_check CHECK (refund_attempts >= 0),
ADD COLUMN refund_next_at timestamptz,
ADD COLUMN refund_failed_at timestamptz;

CREATE INDEX payments_refunds_owed_idx ON payments ((COALESCE(refund_next_at, refund_due_at)), payment_id)
WHERE
  refund_due_at IS NOT NULL
  AND payment_status IN ('succeeded', 'failed');

-- +goose Down
DROP INDEX IF EXISTS payments_refunds_owed_idx;

ALTER TABLE payments
DROP COLUMN IF EXISTS refund_failed_at,
DROP COLUMN IF EXISTS refund_next_at,
DROP COLUMN IF EXISTS refund_attempts,
DROP COLUMN IF EXISTS provider_session_id;

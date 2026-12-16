-- Step 5, webhook follow-up of build step 4 (item 2): what each stored
-- provider event did.
--
--   applied: it changed the payment (or, for a parked refund, it was
--            applied later, when the payment's success arrived);
--   ignored: stored, nothing changed: an unknown reference, or an event
--            that doesn't apply to the payment's state;
--   parked:  a payment.refunded that arrived before the payment took any
--            money we know of (pending, or failed owing nothing). Answered
--            2xx and kept: when the payment's success is applied, the
--            payment goes on to refunded in the same transaction and the
--            row becomes applied. One that never meets a success stays
--            parked (the payment owes nothing).
--
-- Rows stored before this migration: applied, or ignored when they have no
-- payment (an unknown reference). An impossible transition stored earlier
-- can't be told apart and stays applied.

-- +goose Up
ALTER TABLE payment_events
ADD COLUMN outcome text NOT NULL DEFAULT 'applied' CONSTRAINT payment_events_outcome_check CHECK (
  outcome IN ('applied', 'ignored', 'parked')
);

UPDATE payment_events
SET
  outcome = 'ignored'
WHERE
  payment_id IS NULL;

-- Every insert says its outcome.
ALTER TABLE payment_events
ALTER COLUMN outcome
DROP DEFAULT;

-- A payment's parked refunds are found through payment_events_payment_id_idx
-- (a payment has a handful of events): no index of their own.

-- +goose Down
ALTER TABLE payment_events
DROP COLUMN IF EXISTS outcome;

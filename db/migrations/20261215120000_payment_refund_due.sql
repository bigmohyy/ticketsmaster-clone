-- Step 5, build step 4 (decided 2026-12-15, option B): a refund we owe.
--
-- The webhook sets refund_due_at when money arrived that can't become an
-- order: a success after the hold ended or past its expiry, on a payment
-- we had already failed, for a cancelled event, or with an amount or
-- currency that doesn't match the payment. The status still follows the
-- provider (a pending payment becomes succeeded, a failed one stays
-- failed); refund_due_at marks the money to give back. Build step 5's
-- refunds job asks the provider for each, and the provider's
-- payment.refunded event moves the payment to refunded.

-- +goose Up
ALTER TABLE payments
ADD COLUMN refund_due_at timestamptz;

-- The refunds job: the refunds still owed, oldest first.
CREATE INDEX payments_refund_due_idx ON payments (refund_due_at)
WHERE
  refund_due_at IS NOT NULL
  AND payment_status <> 'refunded';

-- +goose Down
DROP INDEX IF EXISTS payments_refund_due_idx;

ALTER TABLE payments
DROP COLUMN IF EXISTS refund_due_at;

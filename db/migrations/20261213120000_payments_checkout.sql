-- +goose Up
-- Payments (step 5, docs/api-design.md "Step 5 design" 5.4, agreed
-- 2026-12-13).

-- 1. payments: the provider's checkout page, when its session ends, and
--    when the fan paid. provider_payment_id now holds OUR reference
--    (pay_<random>), sent to the provider as its idempotency key (D5).
--    All three are nullable: checkout_url is set by a short update after
--    the provider call (a retry that finds it empty calls again with the
--    same reference); paid_at comes from the signed success webhook.
ALTER TABLE payments
ADD COLUMN checkout_url text,
ADD COLUMN session_expires_at timestamptz, -- = the extended hold's expires_at (D6)
ADD COLUMN paid_at timestamptz;

-- 2. Every event the provider sent, stored once (D4), in the same
--    transaction as the change it caused: a redelivery hits the unique key
--    and does nothing. payment_id is NULL for an event whose reference we
--    don't know (recorded, answered 2xx, logged: D16).
CREATE TABLE
  payment_events (
    payment_event_id BIGSERIAL PRIMARY KEY,
    provider_id bigint NOT NULL REFERENCES payment_providers (provider_id) ON DELETE RESTRICT,
    provider_event_id text NOT NULL, -- "evt_41a9", the same across the provider's retries
    payment_id bigint REFERENCES payments (payment_id) ON DELETE RESTRICT,
    event_type text NOT NULL, -- "payment.succeeded"
    received_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (provider_id, provider_event_id)
  );

CREATE INDEX payment_events_payment_id_idx ON payment_events (payment_id);

-- 3. The payment-expiry job: which pending payments' sessions have ended
--    (D15). "Does this hold have a pending payment?" (the hold expiry, D9)
--    needs no index of its own: payments_one_live_per_hold_idx (hold_id,
--    WHERE pending or succeeded) answers it.
CREATE INDEX payments_pending_expiry_idx ON payments (session_expires_at)
WHERE
  payment_status = 'pending';

-- 4. The fake provider's row. The dev seed inserts it again (it empties
--    payment_providers).
INSERT INTO
  payment_providers (provider_name)
VALUES
  ('fakepay')
ON CONFLICT (provider_name) DO NOTHING;

-- +goose Down
DROP INDEX IF EXISTS payments_pending_expiry_idx;

DROP TABLE IF EXISTS payment_events;

ALTER TABLE payments
DROP COLUMN IF EXISTS paid_at,
DROP COLUMN IF EXISTS session_expires_at,
DROP COLUMN IF EXISTS checkout_url;

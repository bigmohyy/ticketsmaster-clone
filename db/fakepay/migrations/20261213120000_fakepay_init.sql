-- +goose Up
-- The fake payment provider's own tables (step 5, docs/api-design.md
-- "Step 5 design" 5.4 and 5.5, agreed 2026-12-13), in a schema of their
-- own: fakepay plays a separate company and never reads ours, nor we its.
-- Its migrations live apart from ours, with their own goose version table:
--   goose -dir db/fakepay/migrations -table fakepay_goose_db_version postgres "<url>" up
-- (the version table stays in public: goose creates it before this
-- migration creates the schema). Names are schema-qualified, never through
-- SET search_path, which would outlast the migration on goose's connection.
CREATE SCHEMA IF NOT EXISTS fakepay;

-- Where to send webhooks (one merchant here: our API).
CREATE TABLE
  fakepay.endpoints (
    id BIGSERIAL PRIMARY KEY,
    url text NOT NULL,
    secret text NOT NULL, -- the shared signing secret (a fake: stored as is)
    disabled boolean NOT NULL DEFAULT false,
    consecutive_failures int NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now ()
  );

-- The payment pages.
CREATE TABLE
  fakepay.sessions (
    id text PRIMARY KEY, -- "cs_9d2f..."
    endpoint_id bigint NOT NULL REFERENCES fakepay.endpoints (id),
    reference text NOT NULL, -- "pay_8f3k2", the merchant's idempotency key
    amount_cents bigint NOT NULL CHECK (amount_cents >= 0),
    currency text NOT NULL,
    status text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'paid', 'declined', 'expired', 'refunded')),
    paid_at timestamptz,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now (),
    UNIQUE (endpoint_id, reference)
  );

-- What to send, written in the same transaction as the session change.
CREATE TABLE
  fakepay.outbox (
    id text PRIMARY KEY, -- the event ID, "evt_41a9", the same on every retry
    endpoint_id bigint NOT NULL REFERENCES fakepay.endpoints (id),
    event_type text NOT NULL, -- "payment.succeeded" ...
    payload jsonb NOT NULL,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'exhausted')),
    attempts int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now (),
    created_at timestamptz NOT NULL DEFAULT now ()
  );

CREATE INDEX outbox_due_idx ON fakepay.outbox (next_attempt_at)
WHERE
  status = 'pending';

-- One row per delivery attempt.
CREATE TABLE
  fakepay.deliveries (
    id BIGSERIAL PRIMARY KEY,
    outbox_id text NOT NULL REFERENCES fakepay.outbox (id),
    status_code int, -- NULL on a timeout or a connection error
    error text,
    response_body text, -- the first 2 KB
    duration_ms int,
    attempted_at timestamptz NOT NULL DEFAULT now ()
  );

CREATE INDEX deliveries_outbox_idx ON fakepay.deliveries (outbox_id);

-- +goose Down
DROP SCHEMA IF EXISTS fakepay CASCADE;

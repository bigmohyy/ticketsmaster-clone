-- The fake payment provider's queries (cmd/fakepay; docs/api-design.md
-- "Step 5 design" 5.5). Generated into internal/fakepay/db.

-- name: UpsertEndpoint :exec
-- UpsertEndpoint points the endpoint id at url with secret, creating it the
-- first time, and enables it again (startup: one row with a fixed ID, so two
-- instances starting together can't create two).
INSERT INTO
  fakepay.endpoints (id, url, secret)
VALUES
  ($1, $2, $3)
ON CONFLICT (id) DO UPDATE
SET
  url = EXCLUDED.url,
  secret = EXCLUDED.secret,
  disabled = false,
  consecutive_failures = 0,
  failing_since = NULL;

-- name: GetEndpointDisabled :one
-- GetEndpointDisabled reports whether the endpoint is disabled: POST
-- /events/{id}/resend answers 409 endpoint_disabled then, instead of
-- queueing an event that would wait unsent until its window ends.
SELECT
  disabled
FROM
  fakepay.endpoints
WHERE
  id = $1;

-- name: EnableEndpoint :execrows
-- EnableEndpoint enables the endpoint again, its failures forgotten (POST
-- /endpoint/enable).
UPDATE fakepay.endpoints
SET
  disabled = false,
  consecutive_failures = 0,
  failing_since = NULL
WHERE
  id = $1;

-- name: CreateSession :one
-- CreateSession opens a session, or returns nothing when the endpoint
-- already has one with this reference (the caller then reads that one:
-- the reference is the merchant's idempotency key).
INSERT INTO
  fakepay.sessions (id, endpoint_id, reference, amount_cents, currency, expires_at)
VALUES
  ($1, $2, $3, $4, $5, $6)
ON CONFLICT (endpoint_id, reference) DO NOTHING
RETURNING
  *;

-- name: GetSessionByReference :one
SELECT
  *
FROM
  fakepay.sessions
WHERE
  endpoint_id = $1
  AND reference = $2;

-- name: GetSession :one
-- GetSession reads one of this endpoint's sessions: another endpoint's is
-- not found (build step 3's last review, item 2).
SELECT
  *
FROM
  fakepay.sessions
WHERE
  endpoint_id = sqlc.arg (endpoint_id)
  AND id = sqlc.arg (id);

-- name: LockSession :one
-- LockSession reads a session for a change, with now() (the
-- transaction's start) to judge its expiry by. Only this endpoint's.
SELECT
  sqlc.embed(s),
  now()::timestamptz AS now
FROM
  fakepay.sessions s
WHERE
  s.endpoint_id = sqlc.arg (endpoint_id)
  AND s.id = sqlc.arg (id)
FOR UPDATE;

-- name: SetSessionStatus :one
-- SetSessionStatus moves a locked session to status; paid sets paid_at
-- now. Returns the session and now() (the event's time). Only this
-- endpoint's: no row for another's.
UPDATE fakepay.sessions
SET
  status = sqlc.arg (status),
  paid_at = CASE
    WHEN sqlc.arg (status) = 'paid' THEN now()
    ELSE paid_at
  END
WHERE
  endpoint_id = sqlc.arg (endpoint_id)
  AND id = sqlc.arg (id)
RETURNING
  *,
  now()::timestamptz AS event_at;

-- name: ListSessionsToExpire :many
-- ListSessionsToExpire locks up to batch_size of the endpoint's open
-- sessions past their expiry, skipping any another transaction has locked
-- (being completed now: it decides).
SELECT
  id
FROM
  fakepay.sessions
WHERE
  endpoint_id = sqlc.arg (endpoint_id)
  AND status = 'open'
  AND expires_at <= now()
ORDER BY
  expires_at
LIMIT
  sqlc.arg (batch_size)
FOR UPDATE
  SKIP LOCKED;

-- name: InsertOutbox :exec
-- InsertOutbox queues an event, due after delay_ms, held back for at most
-- hold_ms (0: not held), its retry window window_ms from when it is first
-- due (held or not). Called in the same transaction as the session change
-- it reports.
INSERT INTO
  fakepay.outbox (
    id,
    endpoint_id,
    event_type,
    payload,
    session_id,
    next_attempt_at,
    copies,
    fail_first,
    held_until,
    deliver_until
  )
VALUES
  (
    sqlc.arg (id),
    sqlc.arg (endpoint_id),
    sqlc.arg (event_type),
    sqlc.arg (payload),
    sqlc.arg (session_id),
    now() + sqlc.arg (delay_ms)::bigint * interval '1 millisecond',
    sqlc.arg (copies),
    sqlc.arg (fail_first),
    CASE
      WHEN sqlc.arg (hold_ms)::bigint > 0 THEN now() + sqlc.arg (hold_ms)::bigint * interval '1 millisecond'
    END,
    now() + (
      GREATEST(sqlc.arg (delay_ms)::bigint, sqlc.arg (hold_ms)::bigint) + sqlc.arg (window_ms)::bigint
    ) * interval '1 millisecond'
  );

-- name: ExhaustOverdueEvents :many
-- ExhaustOverdueEvents ends the endpoint's due events past their retry
-- window that a claim took but no attempt was recorded for (a worker that
-- died mid-send, again and again), or that waited on the disabled
-- endpoint: exhausted, never sent again. An event whose last attempt was
-- scheduled at the window's end is left to that attempt.
UPDATE fakepay.outbox o
SET
  status = 'exhausted',
  claimed_at = NULL
FROM
  fakepay.endpoints e
WHERE
  e.id = o.endpoint_id
  AND o.endpoint_id = sqlc.arg (endpoint_id)
  AND o.status = 'pending'
  AND o.next_attempt_at <= now()
  AND o.deliver_until <= now()
  AND (
    o.claimed_at IS NOT NULL
    OR e.disabled
  )
RETURNING
  o.id,
  o.event_type,
  o.attempts;

-- name: ClaimDueEvent :one
-- ClaimDueEvent takes the endpoint's oldest due event (held-back ones wait
-- until released or their hold ends; none while the endpoint is disabled;
-- none claimed before, never recorded, and past its window: those are
-- ExhaustOverdueEvents'), skipping any another worker has locked, and
-- leases it: its next attempt moves lease_ms ahead, claimed_at is set, and
-- the claim commits, so the send (up to its timeout) runs outside any
-- transaction. If the worker dies mid-send, the event is due again when the
-- lease ends. It returns claimed_at (now(): the claim's own), which the
-- recording queries match, so a worker stalled past its lease can neither
-- count an attempt twice nor clear another worker's claim. The pick is a MATERIALIZED CTE, so it runs once (found in
-- build step 2: as a FROM subquery, the planner rescanned it per outer row
-- and leased every due event while returning one; that plan is the
-- planner's choice, so the test that caught it depends on the plan too).
WITH
  due AS MATERIALIZED (
    SELECT
      d.id
    FROM
      fakepay.outbox d
      JOIN fakepay.endpoints de ON de.id = d.endpoint_id
    WHERE
      d.endpoint_id = sqlc.arg (endpoint_id)
      AND d.status = 'pending'
      AND NOT de.disabled
      AND d.next_attempt_at <= now()
      AND (
        d.held_until IS NULL
        OR d.held_until <= now()
      )
      AND (
        d.claimed_at IS NULL
        OR d.deliver_until > now()
      )
    ORDER BY
      d.next_attempt_at,
      d.created_at
    LIMIT
      1
    FOR UPDATE OF
      d SKIP LOCKED
  )
UPDATE fakepay.outbox o
SET
  next_attempt_at = now() + sqlc.arg (lease_ms)::bigint * interval '1 millisecond',
  claimed_at = now()
FROM
  due,
  fakepay.endpoints e
WHERE
  o.id = due.id
  AND e.id = o.endpoint_id
RETURNING
  o.id,
  o.endpoint_id,
  o.event_type,
  o.payload::text AS payload,
  o.session_id,
  o.attempts,
  o.copies,
  o.sent_copies,
  o.fail_first,
  o.deliver_until,
  now()::timestamptz AS claimed_at,
  e.url,
  e.secret;

-- name: RecordDelivery :exec
INSERT INTO
  fakepay.deliveries (outbox_id, status_code, error, response_body, duration_ms)
VALUES
  ($1, $2, $3, $4, $5);

-- name: EventDelivered :one
-- EventDelivered counts a 2xx: the event is delivered once every copy has
-- been, else the next copy is due now. Returns its new status; no row when
-- the event is no longer pending or no longer under this claim (a worker
-- whose lease ran out while another claimed, delivered or exhausted it:
-- nothing to change).
UPDATE fakepay.outbox
SET
  attempts = attempts + 1,
  sent_copies = sent_copies + 1,
  status = CASE
    WHEN sent_copies + 1 >= copies THEN 'delivered'
    ELSE 'pending'
  END,
  next_attempt_at = now(),
  claimed_at = NULL
WHERE
  id = sqlc.arg (id)
  AND status = 'pending'
  AND claimed_at = sqlc.arg (claimed_at)::timestamptz
RETURNING
  status;

-- name: EventFailed :one
-- EventFailed counts a failed attempt: exhausted once its retry window has
-- ended, else due again after retry_ms, at the latest at the window's end
-- (a last attempt there). Returns its new status; no row when the event is
-- no longer pending or no longer under this claim (as EventDelivered).
UPDATE fakepay.outbox
SET
  attempts = attempts + 1,
  status = CASE
    WHEN now() >= deliver_until THEN 'exhausted'
    ELSE 'pending'
  END,
  next_attempt_at = LEAST(
    now() + sqlc.arg (retry_ms)::bigint * interval '1 millisecond',
    deliver_until
  ),
  claimed_at = NULL
WHERE
  id = sqlc.arg (id)
  AND status = 'pending'
  AND claimed_at = sqlc.arg (claimed_at)::timestamptz
RETURNING
  status;

-- name: ReleaseClaim :exec
-- ReleaseClaim gives back a claim whose send the shutdown cut off: the
-- event is due again now, unclaimed (after a restart it is simply sent;
-- left claimed, it would be exhausted unsent once past its window). Only
-- under this claim, still pending.
UPDATE fakepay.outbox
SET
  claimed_at = NULL,
  next_attempt_at = now()
WHERE
  id = sqlc.arg (id)
  AND status = 'pending'
  AND claimed_at = sqlc.arg (claimed_at)::timestamptz;

-- name: ReleaseHeldBack :execrows
-- ReleaseHeldBack releases the session's held-back events: another of its
-- events (delivered_id) has just been delivered. Each is then due as it was
-- (its webhook delay still applies).
UPDATE fakepay.outbox
SET
  held_until = NULL
WHERE
  session_id = sqlc.arg (session_id)
  AND id <> sqlc.arg (delivered_id)
  AND status = 'pending'
  AND held_until IS NOT NULL;

-- name: GetEventStatus :one
SELECT
  status
FROM
  fakepay.outbox
WHERE
  id = $1
  AND endpoint_id = $2;

-- name: ResendEvent :one
-- ResendEvent sends a delivered or exhausted event again (POST
-- /events/{id}/resend): pending, due now, one copy, no simulated failures
-- or hold, a new retry window and backoff. A pending event isn't touched
-- (no row): it is being sent already.
UPDATE fakepay.outbox
SET
  status = 'pending',
  attempts = 0,
  copies = 1,
  sent_copies = 0,
  fail_first = 0,
  held_until = NULL,
  claimed_at = NULL,
  next_attempt_at = now(),
  deliver_until = now() + sqlc.arg (window_ms)::bigint * interval '1 millisecond'
WHERE
  id = sqlc.arg (id)
  AND endpoint_id = sqlc.arg (endpoint_id)
  AND status <> 'pending'
RETURNING
  id,
  event_type,
  status;

-- name: EndpointSucceeded :exec
UPDATE fakepay.endpoints
SET
  consecutive_failures = 0,
  failing_since = NULL
WHERE
  id = $1;

-- name: EndpointFailed :one
-- EndpointFailed counts a failure; the endpoint is disabled at a failure
-- that comes more than disable_after_ms after failing_since (the first
-- failure since the last success: measured, not a count of attempts).
-- Returns whether this update disabled it (false when it already was).
WITH
  before AS (
    SELECT
      id,
      disabled
    FROM
      fakepay.endpoints
    WHERE
      id = sqlc.arg (endpoint_id)::bigint
    FOR UPDATE
  )
UPDATE fakepay.endpoints e
SET
  consecutive_failures = e.consecutive_failures + 1,
  failing_since = COALESCE(e.failing_since, now()),
  -- the first failure of a run has no failing_since yet: not disabled
  disabled = e.disabled
  OR COALESCE(
    e.failing_since < now() - sqlc.arg (disable_after_ms)::bigint * interval '1 millisecond',
    false
  )
FROM
  before
WHERE
  e.id = before.id
RETURNING
  (
    e.disabled
    AND NOT before.disabled
  )::boolean AS newly_disabled;

-- name: Ping :one
SELECT
  1;

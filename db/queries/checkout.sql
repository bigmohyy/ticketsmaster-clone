-- name: LockActiveHold :one
-- LockActiveHold locks the fan's active hold for an event, if any, and says
-- whether it is already past its expiry: POST /holds expires such a stale
-- hold, in its own transaction, before claiming. Holds (step 4,
-- docs/api-design.md "Step 4 design"): the lock order everywhere is the
-- hold row first, then tickets sorted by ticket_id (4.4), and every time is
-- Postgres's now(), never the API's clock, so the API and the worker can't
-- disagree about what has expired.
SELECT
  hold_id,
  expires_at,
  (expires_at <= now())::boolean AS past_expiry
FROM
  holds
WHERE
  user_id = sqlc.arg (user_id)
  AND event_id = sqlc.arg (event_id)
  AND hold_status = 'active'
FOR UPDATE;

-- name: LockHold :one
-- LockHold locks one of the fan's holds by ID (another fan's is not found,
-- so it is never locked): PATCH and DELETE take this lock before touching
-- a hold's tickets (the expiry worker, acting for no fan, uses
-- LockHoldForExpiry). past_expiry is by Postgres's clock.
SELECT
  hold_id,
  event_id,
  hold_status,
  expires_at,
  ended_at,
  rush,
  (
    hold_status = 'active'
    AND expires_at <= now()
  )::boolean AS past_expiry
FROM
  holds
WHERE
  hold_id = sqlc.arg (hold_id)
  AND user_id = sqlc.arg (user_id)
FOR UPDATE;

-- name: LockHoldForExpiry :one
-- LockHoldForExpiry is LockHold for the expiry worker, which acts for no
-- fan. It finds the hold only while it is still active and past its
-- expiry, re-checked after the lock: a PATCH or DELETE that ended it
-- meanwhile leaves nothing to do. NOWAIT (decided 2026-12-10, replacing
-- SKIP LOCKED): a hold another transaction has locked (a PATCH, a DELETE,
-- a payment) fails at once with lock_not_available (55P03), never waited
-- for; the worker counts it as skipped, like a lock timeout, and the next
-- run tries it again. Unlike SKIP LOCKED, which made a locked hold look
-- like one with nothing to do, a hold locked run after run is reported.
SELECT
  hold_id,
  event_id
FROM
  holds
WHERE
  hold_id = sqlc.arg (hold_id)
  AND hold_status = 'active'
  AND expires_at <= now()
FOR UPDATE NOWAIT;

-- name: CreateHold :one
-- CreateHold starts an active hold lasting duration_ms from now, rush when
-- it was created in rush (its length is then the rush one). The unique
-- index holds_one_active_per_user_event_idx refuses a second active hold
-- for the same fan and event: a racing POST gets a unique violation,
-- answered 409 hold_exists. Its length is fixed here, in Postgres.
INSERT INTO
  holds (user_id, event_id, expires_at, rush)
VALUES
  (
    sqlc.arg (user_id),
    sqlc.arg (event_id),
    now() + sqlc.arg (duration_ms)::bigint * interval '1 millisecond',
    sqlc.arg (rush)
  )
RETURNING
  hold_id,
  expires_at,
  created_at;

-- name: EndHold :execrows
-- EndHold ends an active hold: expired, released or converted (paid), with
-- ended_at now. It changes nothing once the hold has ended, so ended_at is
-- set once and never moves. Call it with the hold locked.
UPDATE holds
SET
  hold_status = sqlc.arg (status),
  ended_at = now(),
  updated_at = now()
WHERE
  hold_id = sqlc.arg (hold_id)
  AND hold_status = 'active';

-- name: ClaimTickets :many
-- ClaimTickets holds the requested tickets for hold_id, all of an event,
-- copying each release's price into held_price, and returns the tickets it
-- claimed with their sections (for the cache). Only tickets still
-- available are claimed: fewer rows than requested means another fan got
-- some, and the caller rolls back (all-or-nothing). Nothing is claimed
-- for a hold that isn't active, or is for another event. That check reads
-- the hold without locking it, so it is only sound for a caller holding
-- the hold's row lock (every caller does: POST creates the hold in the
-- same transaction, PATCH locks it first); without that lock, a release
-- committing right after the check could still leave tickets in an ended
-- hold.
--
-- release_ids gives, for each ticket_ids entry (same position), the release
-- whose sale windows the caller checked: a ticket moved to another release
-- since (an organizer moving seats, possibly to one not on sale) is not
-- claimed, so fewer rows come back, and the caller answers 409
-- tickets_unavailable (decided 2026-12-04). The price copied is then always
-- that release's. Likewise a ticket whose seat is no longer in the event's
-- layout (the event moved to another layout since the check; the
-- database can't enforce it) is not claimed (decided 2026-12-05).
--
-- The tickets are locked first, sorted by ticket_id (the MATERIALIZED CTE
-- runs on its own, before the UPDATE), so two claims of overlapping seats
-- take their locks in the same order and can't deadlock. A ticket another
-- transaction is claiming is waited for, then re-checked: once that
-- commits, it is held, and this claim leaves it out.
WITH
  locked AS MATERIALIZED (
    SELECT
      t.ticket_id
    FROM
      tickets t
    WHERE
      t.event_id = sqlc.arg (event_id)
      AND t.ticket_id = ANY (sqlc.arg (ticket_ids)::bigint[])
      -- the ticket's entry in release_ids (ticket_ids has no duplicates)
      AND t.release_id = (sqlc.arg (release_ids)::bigint[]) [
        array_position(sqlc.arg (ticket_ids)::bigint[], t.ticket_id)
      ]
      -- the seat in the event's layout
      AND EXISTS (
        SELECT
          1
        FROM
          seats s
          JOIN sections sec ON sec.section_id = s.section_id
          JOIN events e ON e.event_id = t.event_id
        WHERE
          s.seat_id = t.seat_id
          AND sec.layout_id = e.layout_id
      )
      AND t.ticket_status = 'available'
      AND EXISTS (
        SELECT
          1
        FROM
          holds h
        WHERE
          h.hold_id = sqlc.arg (hold_id)::bigint
          AND h.event_id = sqlc.arg (event_id)
          AND h.hold_status = 'active'
      )
    ORDER BY
      t.ticket_id
    FOR UPDATE
  )
UPDATE tickets t
SET
  ticket_status = 'held',
  hold_id = sqlc.arg (hold_id)::bigint,
  held_price = r.price,
  updated_at = now()
FROM
  locked l,
  releases r,
  seats s
WHERE
  t.ticket_id = l.ticket_id
  AND r.release_id = t.release_id
  AND s.seat_id = t.seat_id
  AND t.ticket_status = 'available'
RETURNING
  t.ticket_id,
  s.section_id;

-- name: FreeAllHoldTickets :many
-- FreeAllHoldTickets makes every ticket of a hold available again (the
-- hold is ending), and returns them with their sections (for the cache).
-- Locked sorted by ticket_id, like ClaimTickets. Call it with the hold
-- locked: the hold's row lock is what keeps its tickets from changing
-- meanwhile. Only held tickets are touched: a sold ticket keeps its owner.
WITH
  locked AS MATERIALIZED (
    SELECT
      t.ticket_id
    FROM
      tickets t
    WHERE
      t.hold_id = sqlc.arg (hold_id)::bigint
      AND t.ticket_status = 'held'
    ORDER BY
      t.ticket_id
    FOR UPDATE
  )
UPDATE tickets t
SET
  ticket_status = 'available',
  hold_id = NULL,
  held_price = NULL,
  updated_at = now()
FROM
  locked l,
  seats s
WHERE
  t.ticket_id = l.ticket_id
  AND s.seat_id = t.seat_id
RETURNING
  t.ticket_id,
  s.section_id;

-- name: FreeHoldTickets :many
-- FreeHoldTickets makes some of a hold's tickets available again (PATCH
-- removing them): only those among ticket_ids that this hold has. Returns
-- them with their sections, locks and touches tickets like
-- FreeAllHoldTickets. Call it with the hold locked.
WITH
  locked AS MATERIALIZED (
    SELECT
      t.ticket_id
    FROM
      tickets t
    WHERE
      t.hold_id = sqlc.arg (hold_id)::bigint
      AND t.ticket_status = 'held'
      AND t.ticket_id = ANY (sqlc.arg (ticket_ids)::bigint[])
    ORDER BY
      t.ticket_id
    FOR UPDATE
  )
UPDATE tickets t
SET
  ticket_status = 'available',
  hold_id = NULL,
  held_price = NULL,
  updated_at = now()
FROM
  locked l,
  seats s
WHERE
  t.ticket_id = l.ticket_id
  AND s.seat_id = t.seat_id
RETURNING
  t.ticket_id,
  s.section_id;

-- name: LockTickets :many
-- LockTickets locks the given tickets of an event, sorted by ticket_id,
-- and returns the IDs it locked. PATCH /holds takes it right after the
-- hold's lock, for the added and removed tickets together, before changing
-- anything: its claim and its freeing then only re-take locks it already
-- has, so the change as a whole keeps the lock order (the hold, then
-- tickets by ID).
SELECT
  ticket_id
FROM
  tickets
WHERE
  event_id = sqlc.arg (event_id)
  AND ticket_id = ANY (sqlc.arg (ticket_ids)::bigint[])
ORDER BY
  ticket_id
FOR UPDATE;

-- name: GetTicketsForHold :many
-- GetTicketsForHold returns the requested tickets with what POST and PATCH
-- check: their event, release and section, their status and hold, and
-- whether the seat is in the event's layout (the database can't enforce
-- it; a ticket whose seat isn't is answered like one of another event,
-- decided 2026-12-03). Missing IDs are simply not returned.
SELECT
  t.ticket_id,
  t.event_id,
  t.release_id,
  s.section_id,
  t.ticket_status,
  t.hold_id,
  (sec.layout_id = e.layout_id)::boolean AS seat_in_layout
FROM
  tickets t
  JOIN seats s ON s.seat_id = t.seat_id
  JOIN sections sec ON sec.section_id = s.section_id
  JOIN events e ON e.event_id = t.event_id
WHERE
  t.ticket_id = ANY (sqlc.arg (ticket_ids)::bigint[])
ORDER BY
  t.ticket_id;

-- name: OpenWindowsForReleases :many
-- OpenWindowsForReleases returns the sale windows open now (starts_at <=
-- now() < ends_at, the catalog's rule) for the given releases, with their
-- presale codes (NULL for a public window). The codes never leave the
-- service: it compares them in constant time.
SELECT
  w.release_id,
  w.starts_at,
  w.presale_code
FROM
  release_windows w
WHERE
  w.release_id = ANY (sqlc.arg (release_ids)::bigint[])
  AND w.starts_at <= now()
  AND w.ends_at > now();

-- name: ReleaseLimitCounts :many
-- ReleaseLimitCounts returns, for those of release_ids (the event's) that
-- have a per_fan_limit, the limit and what the fan already has in each:
-- the tickets they own plus those in their active hold (6.2), counted as
-- CountTicketsTowardLimit counts the event's, each on its index. By
-- release ID. The releases aren't locked (6.8 L4): a lowering committing
-- just after this read is like one made after the hold.
SELECT
  r.release_id,
  r.per_fan_limit::int AS per_fan_limit,
  (
    (
      SELECT
        count(*)
      FROM
        tickets t
      WHERE
        t.owner_id = sqlc.arg (user_id)::bigint
        AND t.event_id = sqlc.arg (event_id)
        AND t.ticket_status = 'sold'
        AND t.release_id = r.release_id
    ) + (
      SELECT
        count(*)
      FROM
        holds h
        JOIN tickets t ON t.hold_id = h.hold_id
      WHERE
        h.user_id = sqlc.arg (user_id)
        AND h.event_id = sqlc.arg (event_id)
        AND h.hold_status = 'active'
        AND t.ticket_status = 'held'
        AND t.release_id = r.release_id
    )
  )::bigint AS counted
FROM
  releases r
WHERE
  r.release_id = ANY (sqlc.arg (release_ids)::bigint[])
  AND r.event_id = sqlc.arg (event_id)
  AND r.per_fan_limit IS NOT NULL
ORDER BY
  r.release_id;

-- name: CountTicketsTowardLimit :one
-- CountTicketsTowardLimit counts what a fan's ticket_limit for an event
-- covers (decided 2026-12-03, 2A): the tickets they own for it plus those in
-- their active hold for it. Two separate counts, each on its own index
-- (tickets_owner_id_idx; holds_one_active_per_user_event_idx, then
-- tickets_hold_id_idx), summed: one WHERE with an OR would scan the
-- event's tickets.
SELECT
  (
    (
      SELECT
        count(*)
      FROM
        tickets t
      WHERE
        t.owner_id = sqlc.arg (user_id)::bigint
        AND t.event_id = sqlc.arg (event_id)
        AND t.ticket_status = 'sold'
    ) + (
      SELECT
        count(*)
      FROM
        holds h
        JOIN tickets t ON t.hold_id = h.hold_id
      WHERE
        h.user_id = sqlc.arg (user_id)
        AND h.event_id = sqlc.arg (event_id)
        AND h.hold_status = 'active'
        AND t.ticket_status = 'held'
    )
  )::bigint AS tickets;

-- name: HoldSpinRetryIn :one
-- HoldSpinRetryIn is the anti-spinning limit (Step 4 design 4.5, step 4):
-- a fan's holds for an event that ended without a purchase (expired or
-- released; paid holds never count) within the last window_ms, by
-- ended_at. It returns a row only when there are at least spin_limit of
-- them: how long until one more hold may start, in milliseconds (at least
-- 1), by Postgres's clock. That is when the spin_limit-th most recent one
-- leaves the window, so fewer than spin_limit are left in it; with exactly
-- spin_limit, the oldest counted. No row: under the limit. The OFFSET walks
-- holds_user_event_ended_at_idx backwards from the newest.
SELECT
  greatest(
    1,
    ceil(
      extract(
        epoch
        FROM
          ended_at + sqlc.arg (window_ms)::bigint * interval '1 millisecond' - now()
      ) * 1000
    )
  )::bigint AS retry_in_ms
FROM
  holds
WHERE
  user_id = sqlc.arg (user_id)
  AND event_id = sqlc.arg (event_id)
  AND hold_status IN ('expired', 'released')
  AND ended_at > now() - sqlc.arg (window_ms)::bigint * interval '1 millisecond'
ORDER BY
  ended_at DESC
OFFSET
  sqlc.arg (spin_limit)::int - 1
LIMIT
  1;

-- name: ListExpiredHolds :many
-- ListExpiredHolds returns up to batch_size active holds past their expiry
-- (by Postgres's clock), oldest first, after (after_expires_at,
-- after_hold_id): the expiry worker pages through the due holds once per
-- run, so a hold it skipped (locked by another transaction) or that failed
-- is not listed again in the same run (holds_active_expires_at_idx). It
-- locks nothing: the worker locks and re-checks each one
-- (LockHoldForExpiry). A hold whose payment is in progress isn't due
-- until its session ended grace_ms ago (build step 5, D9 and D15): the
-- provider's word decides until then.
SELECT
  hold_id,
  expires_at
FROM
  holds
WHERE
  hold_status = 'active'
  AND expires_at <= now()
  AND NOT EXISTS (
    SELECT
      1
    FROM
      payments p
    WHERE
      p.hold_id = holds.hold_id
      AND p.payment_status = 'pending'
      AND p.checkout_url IS NOT NULL
      AND p.session_expires_at > now() - sqlc.arg (grace_ms)::bigint * interval '1 millisecond'
  )
  AND (expires_at, hold_id) > (
    sqlc.arg (after_expires_at)::timestamptz,
    sqlc.arg (after_hold_id)::bigint
  )
ORDER BY
  expires_at,
  hold_id
LIMIT
  sqlc.arg (batch_size);

-- name: NextHoldExpiry :one
-- NextHoldExpiry returns how long until the next active hold is due, in
-- milliseconds by Postgres's clock (negative if one is already due): the
-- expiry worker sleeps that long. A hold is due at its expires_at, or,
-- while its payment is in progress, once that session ended grace_ms ago
-- (build step 5, decision 2), so a paying hold past its expiry doesn't
-- wake the worker every second. The first: the earliest expires_at of
-- the holds without a payment in progress (walking
-- holds_active_expires_at_idx); the second: the earliest end of a paying
-- hold's grace (payments_pending_expiry_idx). No row when neither exists.
SELECT
  due.wait_ms
FROM
  (
    SELECT
      (
        extract(
          epoch
          FROM
            LEAST(
              (
                SELECT
                  h.expires_at
                FROM
                  holds h
                WHERE
                  h.hold_status = 'active'
                  AND NOT EXISTS (
                    SELECT
                      1
                    FROM
                      payments p
                    WHERE
                      p.hold_id = h.hold_id
                      AND p.payment_status = 'pending'
                      AND p.checkout_url IS NOT NULL
                      AND p.session_expires_at > now() - sqlc.arg (grace_ms)::bigint * interval '1 millisecond'
                  )
                ORDER BY
                  h.expires_at
                LIMIT
                  1
              ),
              (
                SELECT
                  min(
                    GREATEST(
                      h.expires_at,
                      p.session_expires_at + sqlc.arg (grace_ms)::bigint * interval '1 millisecond'
                    )
                  )
                FROM
                  payments p
                  JOIN holds h ON h.hold_id = p.hold_id
                WHERE
                  p.payment_status = 'pending'
                  AND p.checkout_url IS NOT NULL
                  AND p.session_expires_at > now() - sqlc.arg (grace_ms)::bigint * interval '1 millisecond'
                  AND h.hold_status = 'active'
              )
            ) - now()
        ) * 1000
      )::bigint AS wait_ms
  ) due
WHERE
  due.wait_ms IS NOT NULL;

-- name: EventInRushPeriod :one
-- EventInRushPeriod is rush's time rule (Step 4 design 4.2): whether any
-- sale window of the event, public or presale, opened less than period_ms
-- ago (starts_at <= now() < starts_at + period), by Postgres's clock like
-- every hold time. The same rule for a new hold and for the event page
-- (decided 2026-12-05): the event's windows, not only the held tickets'.
-- A window that has already closed still counts during its period: the
-- rush it started is not over because a short presale ended. An event the
-- organizer marked high_demand is in its rush period all the time (D10,
-- docs/api-design.md 6.6): rush holds from the first minute.
SELECT
  EXISTS (
    SELECT
      1
    FROM
      events e
    WHERE
      e.event_id = sqlc.arg (event_id)
      AND (
        e.high_demand
        OR EXISTS (
          SELECT
            1
          FROM
            releases r
            JOIN release_windows w ON w.release_id = r.release_id
          WHERE
            r.event_id = e.event_id
            AND w.starts_at <= now()
            AND w.starts_at > now() - sqlc.arg (period_ms)::bigint * interval '1 millisecond'
        )
      )
  )::boolean AS in_period;

-- name: GetEventForHold :one
-- GetEventForHold returns what POST /holds checks about an event, without
-- a lock, for the refusals made before the claim: its status (a draft is
-- hidden like a missing event, a cancelled or postponed one is not on sale)
-- and its ticket_limit. The claim checks them again under the lock
-- (LockEventForHold).
SELECT
  event_status,
  ticket_limit
FROM
  events
WHERE
  event_id = sqlc.arg (event_id);

-- name: LockEventForHold :one
-- LockEventForHold reads what a hold's claim checks about its event (its
-- status, its ticket_limit) in the same statement that takes FOR KEY SHARE
-- on it (6.8 P1). What takes the event FOR UPDATE makes a claim wait, then
-- read what it committed: publish, unpublish, and an event's PATCH and
-- DELETE. Release and window work doesn't (a release's create takes the
-- event FOR NO KEY UPDATE, windows and seat assignment FOR SHARE: neither
-- conflicts with FOR KEY SHARE). A
-- POST's hold insert takes the same lock through its foreign key; a PATCH
-- takes it here, before the hold's lock (event → hold → payment →
-- tickets).
SELECT
  event_status,
  ticket_limit
FROM
  events
WHERE
  event_id = sqlc.arg (event_id)
FOR KEY SHARE;

-- name: LockActiveEventHolds :many
-- LockActiveEventHolds locks every active hold of an event, by hold ID, for
-- an unpublish (6.8 P3/P4), which holds the event FOR UPDATE: no new hold
-- or change can start meanwhile. past_expiry by Postgres's clock: such a
-- hold ends as expired.
SELECT
  hold_id,
  (expires_at <= now())::boolean AS past_expiry
FROM
  holds
WHERE
  event_id = sqlc.arg (event_id)
  AND hold_status = 'active'
ORDER BY
  hold_id
FOR UPDATE;

-- name: GetHold :one
-- GetHold reads one of the fan's holds by ID, without a lock (GET
-- /holds/{hold_id}; another fan's is not found). past_expiry is by
-- Postgres's clock: an active hold past it is answered 410 before the
-- worker gets to it.
SELECT
  hold_id,
  event_id,
  hold_status,
  expires_at,
  rush,
  (
    hold_status = 'active'
    AND expires_at <= now()
  )::boolean AS past_expiry
FROM
  holds
WHERE
  hold_id = sqlc.arg (hold_id)
  AND user_id = sqlc.arg (user_id);

-- name: GetActiveHoldID :one
-- GetActiveHoldID returns the fan's active hold for an event: the hold_id
-- that 409 hold_exists names when a racing POST lost on the unique index.
SELECT
  hold_id
FROM
  holds
WHERE
  user_id = sqlc.arg (user_id)
  AND event_id = sqlc.arg (event_id)
  AND hold_status = 'active';

-- name: ListHoldTickets :many
-- ListHoldTickets returns a hold's tickets as the API shows them: seat,
-- section, release, and the price copied when they were held, in cents.
SELECT
  t.ticket_id,
  sec.section_id,
  sec.section_name,
  s.row_label,
  s.seat_number,
  r.release_id,
  r.release_name,
  r.release_type,
  (t.held_price * 100)::bigint AS price_cents
FROM
  tickets t
  JOIN seats s ON s.seat_id = t.seat_id
  JOIN sections sec ON sec.section_id = s.section_id
  JOIN releases r ON r.release_id = t.release_id
WHERE
  t.hold_id = sqlc.arg (hold_id)::bigint
  AND t.ticket_status = 'held'
ORDER BY
  t.ticket_id;

-- name: SetLocalLockTimeout :exec
-- SetLocalLockTimeout sets lock_timeout for the rest of the transaction
-- only (SET LOCAL, through set_config with is_local true), e.g. "2s": the
-- expiry worker's, so a hold whose tickets another transaction keeps locked
-- is left for the next run instead of holding the run up.
SELECT
  set_config('lock_timeout', sqlc.arg (lock_timeout)::text, true);

-- Payments (step 5, docs/api-design.md "Step 5 design"). The lock order
-- everywhere: the hold row, then its payment, then tickets by ID (5.3).
-- Every time is Postgres's now(), as for holds.

-- name: LockLivePayment :one
-- LockLivePayment locks the hold's pending or succeeded payment, if any
-- (at most one: payments_one_live_per_hold_idx). Taken after the hold's
-- lock: POST /payments, and PATCH, DELETE and POST /holds' stale-hold path
-- (D8: whether a payment is in progress), and the expiry worker.
-- abandoned (build step 5, D15): a payment in progress (pending with a
-- page) whose session ended over grace_ms ago (PAYMENT_EXPIRY_GRACE) by
-- Postgres's clock without word from the provider: no longer in progress,
-- failed by whoever finds it.
SELECT
  payment_id,
  hold_id,
  provider_payment_id,
  (amount * 100)::bigint AS amount_cents,
  currency,
  payment_status,
  checkout_url,
  session_expires_at,
  created_at,
  (
    payment_status = 'pending'
    AND checkout_url IS NOT NULL
    AND session_expires_at IS NOT NULL
    AND NOT (
      session_expires_at > now() - sqlc.arg (grace_ms)::bigint * interval '1 millisecond'
    )
  )::boolean AS abandoned
FROM
  payments
WHERE
  hold_id = sqlc.arg (hold_id)
  AND payment_status IN ('pending', 'succeeded')
FOR UPDATE;

-- name: CountHoldPayments :one
-- CountHoldPayments counts the hold's payments two ways. attempts: those
-- that got a checkout page, at most PAYMENT_MAX_ATTEMPTS_PER_HOLD (D7;
-- also limits card testing); a payment failed before it had a page (the
-- provider refused it, or the hold was changed, released or expired first) never
-- reached the fan and isn't an attempt (review of build step 3, item 1).
-- payment_rows: every row, at most PAYMENT_MAX_ROWS_PER_HOLD, so a loop of
-- unstarted payments can't grow the table without bound (last round,
-- item 3); a 503's retry reuses its row and adds none.
SELECT
  (count(*) FILTER (WHERE checkout_url IS NOT NULL))::int AS attempts,
  count(*)::int AS payment_rows
FROM
  payments
WHERE
  hold_id = sqlc.arg (hold_id);

-- name: FailUnstartedPayment :execrows
-- FailUnstartedPayment marks a payment failed while it is pending without
-- a checkout page (the provider never opened its session, or refused it).
-- Only such a payment: one with a page is in progress, and only its
-- webhook settles it (third review, D8).
UPDATE payments
SET
  payment_status = 'failed',
  updated_at = now()
WHERE
  payment_id = sqlc.arg (payment_id)
  AND payment_status = 'pending'
  AND checkout_url IS NULL;

-- name: HoldAmountCents :one
-- HoldAmountCents sums the prices copied into a locked hold's tickets: what
-- a payment for it would charge (0 when they are all free).
SELECT
  (COALESCE(sum(held_price), 0) * 100)::bigint AS amount_cents
FROM
  tickets
WHERE
  hold_id = sqlc.arg (hold_id)
  AND ticket_status = 'held';

-- name: ExtendHoldForPayment :one
-- ExtendHoldForPayment extends a locked active hold for its payment (D6):
-- to now + extension, never past created_at + max_lifetime, and never
-- shorter than it already is. Returns the new expires_at, which the
-- provider session shares.
UPDATE holds
SET
  expires_at = GREATEST(
    expires_at,
    LEAST(
      now() + sqlc.arg (extension_ms)::bigint * interval '1 millisecond',
      created_at + sqlc.arg (max_lifetime_ms)::bigint * interval '1 millisecond'
    )
  ),
  updated_at = now()
WHERE
  hold_id = sqlc.arg (hold_id)
  AND hold_status = 'active'
RETURNING
  expires_at;

-- name: CreatePayment :one
-- CreatePayment starts a pending payment for a locked hold: the amount is
-- the sum of the prices copied into its held tickets; the provider by
-- name; provider_payment_id our own reference (pay_<random>, D5), sent to
-- the provider as its idempotency key. No row when the provider name is
-- unknown.
INSERT INTO
  payments (
    user_id,
    hold_id,
    provider_id,
    provider_payment_id,
    amount,
    currency,
    session_expires_at
  )
SELECT
  sqlc.arg (user_id),
  sqlc.arg (hold_id),
  p.provider_id,
  sqlc.arg (reference),
  (
    SELECT
      sum(t.held_price)
    FROM
      tickets t
    WHERE
      t.hold_id = sqlc.arg (hold_id)
      AND t.ticket_status = 'held'
  ),
  sqlc.arg (currency),
  sqlc.arg (session_expires_at)
FROM
  payment_providers p
WHERE
  p.provider_name = sqlc.arg (provider_name)
RETURNING
  payment_id,
  (amount * 100)::bigint AS amount_cents,
  created_at;

-- name: SetPaymentCheckoutURL :execrows
-- SetPaymentCheckoutURL records the provider's checkout page, after the
-- provider call (outside the hold's lock, D5). Only the first URL stands,
-- and only while the payment is still pending: a page that arrives after
-- the payment was failed (its hold released or changed meanwhile) is never
-- stored. No row then.
UPDATE payments
SET
  checkout_url = sqlc.arg (checkout_url),
  updated_at = now()
WHERE
  payment_id = sqlc.arg (payment_id)
  AND payment_status = 'pending'
  AND checkout_url IS NULL;

-- name: SetPaymentProviderSession :execrows
-- SetPaymentProviderSession saves the provider's session ID (cs_…, the
-- handle its refunds take) the first time we learn it, whatever the
-- payment's status (build step 5, decision 1): from the session request's
-- answer, and from a webhook event's session_id while still NULL. The
-- first one stands. The payment's row only.
UPDATE payments
SET
  provider_session_id = sqlc.arg (session_id),
  updated_at = now()
WHERE
  payment_id = sqlc.arg (payment_id)
  AND provider_session_id IS NULL;

-- name: GetPayment :one
-- GetPayment reads one of the fan's payments (GET /payments/{payment_id};
-- another fan's is not found), with its order if it became one (null: no
-- order; a succeeded payment without one is money owed back). Our
-- database only: we never poll the provider.
SELECT
  p.payment_id,
  p.hold_id,
  p.provider_payment_id,
  (p.amount * 100)::bigint AS amount_cents,
  p.currency,
  p.payment_status,
  p.checkout_url,
  p.session_expires_at,
  p.created_at,
  o.order_id
FROM
  payments p
  LEFT JOIN orders o ON o.payment_id = p.payment_id
WHERE
  p.payment_id = sqlc.arg (payment_id)
  AND p.user_id = sqlc.arg (user_id);

-- name: GetHoldOrderPayment :one
-- GetHoldOrderPayment reads the payment that paid for a converted hold,
-- through its order, whatever the payment's status now (a provider-side
-- refund after the order leaves it refunded): POST /payments' 200 on a
-- converted hold. Read under the hold's lock.
SELECT
  p.payment_id,
  p.hold_id,
  p.provider_payment_id,
  (p.amount * 100)::bigint AS amount_cents,
  p.currency,
  p.payment_status,
  p.checkout_url,
  p.session_expires_at,
  p.created_at,
  o.order_id
FROM
  orders o
  JOIN payments p ON p.payment_id = o.payment_id
WHERE
  p.hold_id = sqlc.arg (hold_id);

-- name: PaymentEndedByProvider :one
-- PaymentEndedByProvider says whether the provider ended the payment, to
-- tell the fan why its page wasn't handed out: a stored payment.failed or
-- payment.expired event that was applied (one ignored because the payment
-- had already ended doesn't count), or a payment.refunded parked on it
-- (an early refund, which fails a pending payment: follow-up 3 of build
-- step 4, item 3).
SELECT
  EXISTS (
    SELECT
      1
    FROM
      payment_events
    WHERE
      payment_id = sqlc.arg (payment_id)
      AND (
        event_type IN ('payment.failed', 'payment.expired')
        AND outcome = 'applied'
        OR event_type = 'payment.refunded'
        AND outcome = 'parked'
      ))::boolean AS ended;

-- name: GetPaymentProviderID :one
-- GetPaymentProviderID finds a provider's row by name (the webhook's
-- provider, "fakepay"): its events are deduplicated per provider (D4).
SELECT
  provider_id
FROM
  payment_providers
WHERE
  provider_name = sqlc.arg (provider_name);

-- name: FindPaymentByReference :one
-- FindPaymentByReference finds the payment a provider event is about, by
-- our reference (provider_payment_id, D5), without a lock: the webhook
-- then locks its hold, then the payment (hold → payment), and re-checks
-- everything under those locks (5.3).
SELECT
  payment_id,
  hold_id
FROM
  payments
WHERE
  provider_id = sqlc.arg (provider_id)
  AND provider_payment_id = sqlc.arg (reference);

-- name: LockHoldForWebhook :one
-- LockHoldForWebhook locks a payment's hold for the webhook, which acts
-- for no fan (the hold is found through its payment). It waits for the
-- lock: a PATCH, a DELETE or the expiry worker holding it finishes first.
-- past_expiry is by Postgres's clock.
SELECT
  hold_id,
  event_id,
  user_id,
  hold_status,
  expires_at,
  (
    hold_status = 'active'
    AND expires_at <= now()
  )::boolean AS past_expiry
FROM
  holds
WHERE
  hold_id = sqlc.arg (hold_id)
FOR UPDATE;

-- name: LockPayment :one
-- LockPayment locks one payment by ID for the webhook, after its hold's
-- lock (hold → payment).
SELECT
  payment_id,
  hold_id,
  user_id,
  (amount * 100)::bigint AS amount_cents,
  currency,
  payment_status,
  checkout_url,
  paid_at,
  refund_due_at,
  provider_session_id
FROM
  payments
WHERE
  payment_id = sqlc.arg (payment_id)
FOR UPDATE;

-- name: RecordPaymentEvent :execrows
-- RecordPaymentEvent stores a provider event once (D4), in the same
-- transaction as the change it causes, with what it did (outcome:
-- applied, ignored or parked; SetPaymentEventOutcome corrects it once the
-- transaction knows); payment_id is NULL for an event whose reference we
-- don't know. No row when the provider sent this event before (its ID is
-- the same across retries): the caller does nothing.
INSERT INTO
  payment_events (
    provider_id,
    provider_event_id,
    payment_id,
    event_type,
    outcome
  )
VALUES
  (
    sqlc.arg (provider_id),
    sqlc.arg (provider_event_id),
    sqlc.narg (payment_id),
    sqlc.arg (event_type),
    sqlc.arg (outcome)
  )
ON CONFLICT (provider_id, provider_event_id) DO NOTHING;

-- name: SetPaymentEventOutcome :execrows
-- SetPaymentEventOutcome records what a stored event did, in the
-- transaction that stored it (an event ignored or parked under the
-- payment's lock).
UPDATE payment_events
SET
  outcome = sqlc.arg (outcome)
WHERE
  provider_id = sqlc.arg (provider_id)
  AND provider_event_id = sqlc.arg (provider_event_id);

-- name: ApplyParkedRefunds :execrows
-- ApplyParkedRefunds settles a payment's parked refunds when its success
-- is applied, under the payment's lock (every event of a payment is stored
-- under it, so none is added meanwhile): the oldest becomes applied, any
-- other ignored (the provider refunds a payment once). The count says
-- whether there was one: the caller then refunds the payment.
UPDATE payment_events e
SET
  outcome = CASE
    WHEN e.payment_event_id = (
      SELECT
        min(p.payment_event_id)
      FROM
        payment_events p
      WHERE
        p.payment_id = sqlc.arg (payment_id)
        AND p.outcome = 'parked'
    ) THEN 'applied'
    ELSE 'ignored'
  END
WHERE
  e.payment_id = sqlc.arg (payment_id)
  AND e.outcome = 'parked';

-- name: PaymentHasOrder :one
-- PaymentHasOrder says whether the payment itself became an order (a
-- hold's order belongs to the one payment that converted it).
SELECT
  EXISTS (
    SELECT
      1
    FROM
      orders
    WHERE
      payment_id = sqlc.arg (payment_id))::boolean AS has_order;

-- name: SucceedPayment :execrows
-- SucceedPayment records a pending payment's success with the provider's
-- paid_at (from the signed event, D9). refund_due marks money that can't
-- become an order: refund_due_at is set, and build step 5's refunds job
-- gives it back. checkout_url is never touched. No row unless pending.
UPDATE payments
SET
  payment_status = 'succeeded',
  paid_at = sqlc.arg (paid_at),
  refund_due_at = CASE
    WHEN sqlc.arg (refund_due)::boolean THEN now()
  END,
  updated_at = now()
WHERE
  payment_id = sqlc.arg (payment_id)
  AND payment_status = 'pending';

-- name: MarkFailedPaymentRefundDue :execrows
-- MarkFailedPaymentRefundDue records money that arrived on a payment we
-- had already failed (its session paid after we gave up on it): the status
-- stays failed (another payment may be the hold's live one now), paid_at
-- and refund_due_at are set once.
UPDATE payments
SET
  paid_at = COALESCE(paid_at, sqlc.arg (paid_at)),
  refund_due_at = COALESCE(refund_due_at, now()),
  updated_at = now()
WHERE
  payment_id = sqlc.arg (payment_id)
  AND payment_status = 'failed';

-- name: FailPayment :execrows
-- FailPayment records the provider's "declined" or "expired" for a pending
-- payment. checkout_url is kept (the payment did get a page, so it stays
-- an attempt, D7). No row unless pending.
UPDATE payments
SET
  payment_status = 'failed',
  updated_at = now()
WHERE
  payment_id = sqlc.arg (payment_id)
  AND payment_status = 'pending';

-- name: RefundPayment :execrows
-- RefundPayment records the provider's refund: of a succeeded payment, or
-- of a failed one we owed money on (refund_due_at set). No row otherwise.
UPDATE payments
SET
  payment_status = 'refunded',
  updated_at = now()
WHERE
  payment_id = sqlc.arg (payment_id)
  AND (
    payment_status = 'succeeded'
    OR (
      payment_status = 'failed'
      AND refund_due_at IS NOT NULL
    )
  );

-- name: LockHoldTicketsForSale :many
-- LockHoldTicketsForSale locks a locked hold's held tickets, sorted by ID
-- (hold → payment → tickets by ID, 5.3), with their prices in cents and
-- their sections (for the seat cache).
SELECT
  t.ticket_id,
  (t.held_price * 100)::bigint AS held_price_cents,
  s.section_id
FROM
  tickets t
  JOIN seats s ON s.seat_id = t.seat_id
WHERE
  t.hold_id = sqlc.arg (hold_id)
  AND t.ticket_status = 'held'
ORDER BY
  t.ticket_id
FOR UPDATE OF
  t;

-- name: CreateOrder :one
-- CreateOrder records the order a successful payment paid for: paid, its
-- total the payment's amount. orders.payment_id is unique: one order per
-- payment.
INSERT INTO
  orders (user_id, payment_id, total_amount)
VALUES
  (
    sqlc.arg (user_id),
    sqlc.arg (payment_id),
    sqlc.arg (total_cents)::bigint::numeric / 100
  )
RETURNING
  order_id;

-- name: RecordTicketSales :execrows
-- RecordTicketSales writes one ticket_orders row per held ticket of the
-- hold: a first-hand sale, sold by the event's organization, at the price
-- copied into the ticket when it was held. Before SellHoldTickets, which
-- clears that price.
INSERT INTO
  ticket_orders (ticket_id, order_id, from_org_id, sale_price)
SELECT
  t.ticket_id,
  sqlc.arg (order_id),
  e.org_id,
  t.held_price
FROM
  tickets t
  JOIN events e ON e.event_id = t.event_id
WHERE
  t.hold_id = sqlc.arg (hold_id)
  AND t.ticket_status = 'held';

-- name: SellHoldTickets :execrows
-- SellHoldTickets sells the hold's held tickets to its fan (decided
-- 2026-12-15, option A): sold, the owner, each its ticket code (D10), and
-- hold_id and held_price cleared (the price lives on in ticket_orders), so
-- a sold ticket points at no hold. Call it with the tickets locked.
UPDATE tickets t
SET
  ticket_status = 'sold',
  owner_id = sqlc.arg (owner_id),
  barcode = v.code,
  hold_id = NULL,
  held_price = NULL,
  updated_at = now()
FROM
  (
    SELECT
      unnest(sqlc.arg (ticket_ids)::bigint[]) AS ticket_id,
      unnest(sqlc.arg (codes)::text[]) AS code
  ) v
WHERE
  t.ticket_id = v.ticket_id
  AND t.hold_id = sqlc.arg (hold_id)
  AND t.ticket_status = 'held';

-- name: ClaimDueRefund :one
-- ClaimDueRefund claims the payment whose refund has been due longest
-- (build step 5, decisions 3 and 5): money owed back (refund_due_at set),
-- not refunded yet, not given up on (refund_failed_at NULL), and due
-- (refund_next_at, or refund_due_at before the first claim). One
-- statement, so a short transaction of its own: the row is locked with
-- SKIP LOCKED (a webhook or another worker holding it is left alone, never
-- waited for), its attempt counted and its next try pushed back before
-- the provider is called (retry_min_ms doubling per attempt, at most
-- retry_max_ms), so a worker that dies mid-call leaves it due again
-- later, not at once. No row when nothing is due.
UPDATE payments p
SET
  refund_attempts = p.refund_attempts + 1,
  refund_next_at = now() + LEAST(
    sqlc.arg (retry_min_ms)::bigint * power(2, LEAST(p.refund_attempts, 30))::bigint,
    sqlc.arg (retry_max_ms)::bigint
  ) * interval '1 millisecond',
  updated_at = now()
WHERE
  p.payment_id = (
    SELECT
      d.payment_id
    FROM
      payments d
    WHERE
      d.refund_due_at IS NOT NULL
      AND d.payment_status IN ('succeeded', 'failed')
      AND d.refund_failed_at IS NULL
      AND COALESCE(d.refund_next_at, d.refund_due_at) <= now()
    ORDER BY
      COALESCE(d.refund_next_at, d.refund_due_at),
      d.payment_id
    LIMIT
      1
    FOR UPDATE
      SKIP LOCKED
  )
RETURNING
  p.payment_id,
  p.hold_id,
  p.provider_payment_id,
  p.provider_session_id,
  p.refund_attempts,
  p.refund_due_at;

-- name: MarkRefundFailed :execrows
-- MarkRefundFailed gives up on a refund (decision 4): the provider refused
-- it, or there is no session to refund. Only while the money is still
-- owed (a webhook may have refunded it meanwhile) and only once. The
-- payment's row only.
UPDATE payments
SET
  refund_failed_at = now(),
  updated_at = now()
WHERE
  payment_id = sqlc.arg (payment_id)
  AND refund_due_at IS NOT NULL
  AND payment_status IN ('succeeded', 'failed')
  AND refund_failed_at IS NULL;

-- name: RefundStillOwed :one
-- RefundStillOwed says whether a refund the provider answered 401 or 403
-- is still owed (not refunded by its webhook during the call, not given
-- up). The refund itself is left as the claim left it: queued, its
-- backoff pushed (follow-up 2 of build step 5, item 2).
SELECT
  EXISTS (
    SELECT
      1
    FROM
      payments
    WHERE
      payment_id = sqlc.arg (payment_id)
      AND refund_due_at IS NOT NULL
      AND payment_status IN ('succeeded', 'failed')
      AND refund_failed_at IS NULL
  );

-- name: NextRefundDue :one
-- NextRefundDue returns how long until the next refund is due, in
-- milliseconds by Postgres's clock (negative if one is already due): the
-- refunds job sleeps that long. No row when none is owed and not given up
-- on.
SELECT
  (
    extract(
      epoch
      FROM
        COALESCE(refund_next_at, refund_due_at) - now()
    ) * 1000
  )::bigint AS wait_ms
FROM
  payments
WHERE
  refund_due_at IS NOT NULL
  AND payment_status IN ('succeeded', 'failed')
  AND refund_failed_at IS NULL
ORDER BY
  COALESCE(refund_next_at, refund_due_at),
  payment_id
LIMIT
  1;

-- name: OverdueRefunds :many
-- OverdueRefunds lists the refunds someone must look at (decision 4 and
-- REFUND_ALERT_AFTER): still owed after alert_after_ms, or given up on
-- (refund_failed_at), the oldest first, at most max_rows; total counts
-- them all.
SELECT
  payment_id,
  refund_due_at::timestamptz AS refund_due_at,
  refund_attempts,
  refund_failed_at,
  (count(*) OVER ())::int AS total
FROM
  payments
WHERE
  refund_due_at IS NOT NULL
  AND payment_status IN ('succeeded', 'failed')
  AND (
    refund_failed_at IS NOT NULL
    OR refund_due_at <= now() - sqlc.arg (alert_after_ms)::bigint * interval '1 millisecond'
  )
ORDER BY
  refund_due_at,
  payment_id
LIMIT
  sqlc.arg (max_rows);

-- name: CheckoutTotals :one
-- CheckoutTotals counts what exists right now, for the worker's metrics
-- (Phase 2 step 3b, read at the scrape): holds active and not yet past
-- their expiry, holds still active past it that the expiry job would
-- expire now (it is behind or stuck: a hold whose payment is in progress
-- isn't due until its session ended grace_ms ago, the same condition as
-- ListExpiredHolds; 3c fixes), payments in progress (pending with a checkout page whose session
-- hasn't ended), refunds owed and not given up, those owed for longer than
-- alert_after_ms (REFUND_ALERT_AFTER), and refunds given up on
-- (refund_failed_at); and how long the oldest due hold has been due. The
-- worker runs it in a read-only snapshot with JIT off (TurnOffJIT). Each
-- count reads a partial index:
-- holds_active_expires_at_idx, payments_pending_expiry_idx,
-- payments_refunds_owed_idx.
SELECT
  (
    SELECT
      count(*)
    FROM
      holds
    WHERE
      hold_status = 'active'
      AND expires_at > now()
  )::bigint AS active_holds,
  (
    SELECT
      count(*)
    FROM
      holds
    WHERE
      hold_status = 'active'
      AND expires_at <= now()
      AND NOT EXISTS (
        SELECT
          1
        FROM
          payments p
        WHERE
          p.hold_id = holds.hold_id
          AND p.payment_status = 'pending'
          AND p.checkout_url IS NOT NULL
          AND p.session_expires_at > now() - sqlc.arg (grace_ms)::bigint * interval '1 millisecond'
      )
  )::bigint AS holds_past_expiry,
  (
    -- How long the oldest of those holds has been due, in seconds (0 when
    -- none). A hold becomes due at the latest of its expiry and the end of
    -- what its payments with a page held it for: a pending one until its
    -- session ended grace_ms ago, a failed (or later refunded) one until it
    -- failed, at most that same end (3d fixes, item 1; review of 3d's fixes,
    -- call 2: a late failure webhook makes a hold due when it arrives, not
    -- since its expiry). Two lookups, neither run once per due hold (call
    -- 1: a backlog of 50,000 due holds must still read in well under the
    -- worker's 1 s): the first due hold without such a payment, in
    -- holds_active_expires_at_idx's order, and the due holds that had one,
    -- joined and grouped (a hold has at most one pending payment).
    SELECT
      COALESCE(EXTRACT(EPOCH FROM now() - LEAST((
              SELECT
                h.expires_at
              FROM
                holds h
              WHERE
                h.hold_status = 'active'
                AND h.expires_at <= now()
                AND NOT EXISTS (
                  SELECT
                    1
                  FROM
                    payments p
                  WHERE
                    p.hold_id = h.hold_id
                    AND p.checkout_url IS NOT NULL
                    AND p.payment_status IN ('pending', 'failed', 'refunded'))
              ORDER BY
                h.expires_at
              LIMIT 1), (
              SELECT
                min(paid.due_at)
              FROM (
                SELECT
                  GREATEST(h.expires_at, max(
                      CASE WHEN p.payment_status = 'pending' THEN
                        p.session_expires_at + sqlc.arg (grace_ms)::bigint * interval '1 millisecond'
                      ELSE
                        LEAST(p.updated_at, p.session_expires_at + sqlc.arg (grace_ms)::bigint * interval '1 millisecond')
                      END)) AS due_at
                FROM
                  holds h
                  JOIN payments p ON p.hold_id = h.hold_id
                    AND p.checkout_url IS NOT NULL
                    AND p.payment_status IN ('pending', 'failed', 'refunded')
                WHERE
                  h.hold_status = 'active'
                  AND h.expires_at <= now()
                GROUP BY
                  h.hold_id,
                  h.expires_at
                HAVING
                  NOT bool_or(COALESCE(p.payment_status = 'pending'
                      AND p.session_expires_at > now() - sqlc.arg (grace_ms)::bigint * interval '1 millisecond', FALSE))) paid))), 0)
  )::double precision AS oldest_past_expiry_seconds,
  (
    SELECT
      count(*)
    FROM
      payments
    WHERE
      payment_status = 'pending'
      AND checkout_url IS NOT NULL
      AND session_expires_at > now()
  )::bigint AS payments_in_progress,
  (
    SELECT
      count(*)
    FROM
      payments
    WHERE
      refund_due_at IS NOT NULL
      AND payment_status IN ('succeeded', 'failed')
      AND refund_failed_at IS NULL
  )::bigint AS refunds_owed,
  (
    SELECT
      count(*)
    FROM
      payments
    WHERE
      refund_due_at IS NOT NULL
      AND payment_status IN ('succeeded', 'failed')
      AND refund_failed_at IS NULL
      AND refund_due_at <= now() - sqlc.arg (alert_after_ms)::bigint * interval '1 millisecond'
  )::bigint AS refunds_overdue,
  (
    SELECT
      count(*)
    FROM
      payments
    WHERE
      refund_due_at IS NOT NULL
      AND payment_status IN ('succeeded', 'failed')
      AND refund_failed_at IS NOT NULL
  )::bigint AS refunds_given_up;

-- name: TurnOffJIT :exec
-- TurnOffJIT turns Postgres's JIT compilation off until the transaction
-- ends. CheckoutTotals' cost estimate grows with the due holds and passed
-- the JIT thresholds in a 70,000-hold backlog, where compiling took 3 s
-- of a read the worker gives 1 s (review of 3d's fixes, call 1).
SELECT
  set_config('jit', 'off', TRUE);

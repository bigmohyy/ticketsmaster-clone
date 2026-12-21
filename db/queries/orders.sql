-- name: ListUserOrders :many
-- ListUserOrders returns one page of the fan's orders, the newest first
-- (created_at, then order_id, both descending), each with its event and
-- how many tickets it bought. after_created_at / after_order_id: the
-- last order of the previous page (keyset paging); has_cursor false for
-- the first page. An order covers one hold, so one event. Every query
-- here (step 5, build step 6, docs/api-design.md 5.5e) filters by the fan,
-- so another fan's order or ticket is simply not found (404).
SELECT
  o.order_id,
  o.order_status,
  (o.total_amount * 100)::bigint AS total_cents,
  p.currency,
  o.created_at,
  e.event_id,
  e.event_name,
  e.event_status,
  e.starts_at,
  e.ends_at,
  v.venue_name,
  (
    SELECT
      count(*)
    FROM
      ticket_orders tor
    WHERE
      tor.order_id = o.order_id
  )::bigint AS ticket_count
FROM
  orders o
  JOIN payments p ON p.payment_id = o.payment_id
  JOIN holds h ON h.hold_id = p.hold_id
  JOIN events e ON e.event_id = h.event_id
  JOIN venues v ON v.venue_id = e.venue_id
WHERE
  o.user_id = sqlc.arg (user_id)
  AND (
    NOT sqlc.arg (has_cursor)::boolean
    OR (o.created_at, o.order_id) < (
      sqlc.arg (after_created_at)::timestamptz,
      sqlc.arg (after_order_id)::bigint
    )
  )
ORDER BY
  o.created_at DESC,
  o.order_id DESC
LIMIT
  sqlc.arg (page_size);

-- name: GetUserOrder :one
-- GetUserOrder returns one of the fan's orders with its event, its
-- ticket count and its payment's status (decision 6: a payment refunded
-- on the provider's side after the order exists shows here, while the
-- order stays paid). No row for another fan's order.
SELECT
  o.order_id,
  o.order_status,
  (o.total_amount * 100)::bigint AS total_cents,
  p.currency,
  p.payment_id,
  p.payment_status,
  o.created_at,
  e.event_id,
  e.event_name,
  e.event_status,
  e.starts_at,
  e.ends_at,
  v.venue_name,
  (
    SELECT
      count(*)
    FROM
      ticket_orders tor
    WHERE
      tor.order_id = o.order_id
  )::bigint AS ticket_count
FROM
  orders o
  JOIN payments p ON p.payment_id = o.payment_id
  JOIN holds h ON h.hold_id = p.hold_id
  JOIN events e ON e.event_id = h.event_id
  JOIN venues v ON v.venue_id = e.venue_id
WHERE
  o.order_id = sqlc.arg (order_id)
  AND o.user_id = sqlc.arg (user_id);

-- name: ListOrderTickets :many
-- ListOrderTickets is an order's receipt (decision 5, A): the tickets as
-- bought, from ticket_orders (seat, release, the price paid), whoever owns
-- them now, never their ticket code. Ordered by section, row and seat,
-- each shorter first ("S2" before "S10", seat 9 before 10). The price is
-- as bought (sale_price); the release's name and type are read live from
-- releases (decision 5).
-- The caller has already checked the order is the fan's.
SELECT
  t.ticket_id,
  s.section_id,
  s.section_name,
  st.row_label,
  st.seat_number,
  r.release_id,
  r.release_name,
  r.release_type,
  (tor.sale_price * 100)::bigint AS sale_price_cents
FROM
  ticket_orders tor
  JOIN tickets t ON t.ticket_id = tor.ticket_id
  JOIN seats st ON st.seat_id = t.seat_id
  JOIN sections s ON s.section_id = st.section_id
  JOIN releases r ON r.release_id = t.release_id
WHERE
  tor.order_id = sqlc.arg (order_id)
ORDER BY
  length(s.section_name),
  s.section_name,
  length(st.row_label),
  st.row_label,
  length(st.seat_number),
  st.seat_number,
  t.ticket_id;

-- name: ListUserTickets :many
-- ListUserTickets returns one page of the tickets the fan owns now
-- (decision 3): first the upcoming ones (the event's ends_at not passed,
-- by Postgres's clock), the soonest first; then the past ones, the most
-- recent first; ticket_id breaks ties in the same direction. The keyset:
-- the last ticket of the previous page (after_past, after_starts_at,
-- after_ticket_id); has_cursor false for the first page. An event ending
-- between two pages moves its tickets to the past group; a ticket can then
-- be skipped or repeated once, accepted. Each ticket carries its latest
-- sale (its price and currency).
SELECT
  t.ticket_id,
  (e.ends_at <= now())::boolean AS past,
  e.event_id,
  e.event_name,
  e.event_status,
  e.starts_at,
  e.ends_at,
  v.venue_name,
  s.section_id,
  s.section_name,
  st.row_label,
  st.seat_number,
  r.release_id,
  r.release_name,
  r.release_type,
  sale.sale_price_cents,
  sale.currency,
  sale.order_id
FROM
  tickets t
  JOIN events e ON e.event_id = t.event_id
  JOIN venues v ON v.venue_id = e.venue_id
  JOIN seats st ON st.seat_id = t.seat_id
  JOIN sections s ON s.section_id = st.section_id
  JOIN releases r ON r.release_id = t.release_id
  JOIN LATERAL (
    SELECT
      (tor.sale_price * 100)::bigint AS sale_price_cents,
      p.currency,
      tor.order_id
    FROM
      ticket_orders tor
      JOIN orders o ON o.order_id = tor.order_id
      JOIN payments p ON p.payment_id = o.payment_id
    WHERE
      tor.ticket_id = t.ticket_id
    ORDER BY
      tor.created_at DESC,
      tor.order_id DESC
    LIMIT
      1
  ) sale ON true
WHERE
  t.owner_id = sqlc.arg (user_id)::bigint
  AND t.ticket_status = 'sold'
  AND (
    NOT sqlc.arg (has_cursor)::boolean
    OR (
      NOT sqlc.arg (after_past)::boolean
      AND (
        e.ends_at <= now()
        OR (e.starts_at, t.ticket_id) > (
          sqlc.arg (after_starts_at)::timestamptz,
          sqlc.arg (after_ticket_id)::bigint
        )
      )
    )
    OR (
      sqlc.arg (after_past)::boolean
      AND e.ends_at <= now()
      AND (e.starts_at, t.ticket_id) < (
        sqlc.arg (after_starts_at)::timestamptz,
        sqlc.arg (after_ticket_id)::bigint
      )
    )
  )
ORDER BY
  (e.ends_at <= now()),
  CASE
    WHEN e.ends_at > now() THEN e.starts_at
  END ASC,
  CASE
    WHEN e.ends_at > now() THEN t.ticket_id
  END ASC,
  CASE
    WHEN e.ends_at <= now() THEN e.starts_at
  END DESC,
  CASE
    WHEN e.ends_at <= now() THEN t.ticket_id
  END DESC
LIMIT
  sqlc.arg (page_size);

-- name: GetUserTicket :one
-- GetUserTicket returns one ticket the fan owns now, with its ticket code
-- (the barcode column, D10: only here, never in a list) and its latest
-- sale. No row for a ticket the fan doesn't own.
SELECT
  t.ticket_id,
  t.barcode,
  (e.ends_at <= now())::boolean AS past,
  e.event_id,
  e.event_name,
  e.event_status,
  e.starts_at,
  e.ends_at,
  v.venue_name,
  s.section_id,
  s.section_name,
  st.row_label,
  st.seat_number,
  r.release_id,
  r.release_name,
  r.release_type,
  sale.sale_price_cents,
  sale.currency,
  sale.order_id
FROM
  tickets t
  JOIN events e ON e.event_id = t.event_id
  JOIN venues v ON v.venue_id = e.venue_id
  JOIN seats st ON st.seat_id = t.seat_id
  JOIN sections s ON s.section_id = st.section_id
  JOIN releases r ON r.release_id = t.release_id
  JOIN LATERAL (
    SELECT
      (tor.sale_price * 100)::bigint AS sale_price_cents,
      p.currency,
      tor.order_id
    FROM
      ticket_orders tor
      JOIN orders o ON o.order_id = tor.order_id
      JOIN payments p ON p.payment_id = o.payment_id
    WHERE
      tor.ticket_id = t.ticket_id
    ORDER BY
      tor.created_at DESC,
      tor.order_id DESC
    LIMIT
      1
  ) sale ON true
WHERE
  t.ticket_id = sqlc.arg (ticket_id)
  AND t.owner_id = sqlc.arg (user_id)::bigint
  AND t.ticket_status = 'sold';

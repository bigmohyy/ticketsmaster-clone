-- name: GetEventPage :one
-- GetEventPage returns one event with its venue, city, category and
-- subcategory. Drafts are returned too: whether a caller may see a draft
-- is a business rule, decided by the service.
SELECT
  e.event_id,
  e.event_name,
  e.event_status,
  e.ticket_limit,
  e.starts_at,
  e.ends_at,
  e.layout_id,
  v.venue_id,
  v.venue_name,
  c.city_name,
  c.country,
  sc.subcategory_id,
  sc.subcategory_name,
  cat.category_id,
  cat.category_name
FROM
  events e
  JOIN venues v ON v.venue_id = e.venue_id
  JOIN cities c ON c.city_id = v.city_id
  JOIN subcategories sc ON sc.subcategory_id = e.subcategory_id
  JOIN categories cat ON cat.category_id = sc.category_id
WHERE
  e.event_id = $1;

-- name: ListEventPerformers :many
-- ListEventPerformers returns the event's artists. The schema has no billing
-- order (headliner first), so they are sorted by name.
SELECT
  a.artist_id,
  a.artist_name
FROM
  event_artists ea
  JOIN artists a ON a.artist_id = ea.artist_id
WHERE
  ea.event_id = $1
ORDER BY
  a.artist_name,
  a.artist_id;

-- name: ListEventMatches :many
-- ListEventMatches returns the event's matches (sports) with both teams.
SELECT
  m.match_id,
  m.starts_at,
  m.ends_at,
  t1.team_id AS team1_id,
  t1.team_name AS team1_name,
  t2.team_id AS team2_id,
  t2.team_name AS team2_name
FROM
  event_matches m
  JOIN teams t1 ON t1.team_id = m.team1_id
  JOIN teams t2 ON t2.team_id = m.team2_id
WHERE
  m.event_id = $1
ORDER BY
  m.starts_at,
  m.match_id;

-- name: ListEventReleaseStock :many
-- ListEventReleaseStock returns each of the event's releases with its price
-- in cents and how many of its tickets are still 'available'. The LEFT JOIN
-- keeps releases with no tickets at all (they count 0).
SELECT
  r.release_id,
  (r.price * 100)::bigint AS price_cents,
  count(t.ticket_id) FILTER (
    WHERE
      t.ticket_status = 'available'
  ) AS available_tickets
FROM
  releases r
  LEFT JOIN tickets t ON t.release_id = r.release_id
WHERE
  r.event_id = $1
GROUP BY
  r.release_id
ORDER BY
  r.release_id;

-- name: GetLayout :one
-- GetLayout returns one layout (a seating configuration of a venue).
SELECT
  layout_id,
  venue_id,
  layout_name,
  image_path
FROM
  layouts
WHERE
  layout_id = $1;

-- name: ListLayoutSeats :many
-- ListLayoutSeats returns every seat of a layout, one row per seat, sorted
-- the way a map is read: section, row, seat. The LEFT JOIN keeps a section
-- with no seats yet (its seat columns are NULL). Seat numbers are text, so
-- they are sorted by length first: "2" before "10".
SELECT
  s.section_id,
  s.section_name,
  st.seat_id,
  st.row_label,
  st.seat_number,
  st.seat_rating
FROM
  sections s
  LEFT JOIN seats st ON st.section_id = s.section_id
WHERE
  s.layout_id = $1
ORDER BY
  s.section_name,
  s.section_id,
  length(st.row_label),
  st.row_label,
  length(st.seat_number),
  st.seat_number,
  st.seat_id;

-- name: ListSectionSeats :many
-- ListSectionSeats is ListLayoutSeats for one section: the same columns and
-- order, so the same code groups both. Section detail needs only its own
-- section, and a stadium layout is far too big to load for one section.
-- The layout_id condition makes a section of another layout return no rows.
SELECT
  s.section_id,
  s.section_name,
  st.seat_id,
  st.row_label,
  st.seat_number,
  st.seat_rating
FROM
  sections s
  LEFT JOIN seats st ON st.section_id = s.section_id
WHERE
  s.layout_id = sqlc.arg (layout_id)
  AND s.section_id = sqlc.arg (section_id)
ORDER BY
  length(st.row_label),
  st.row_label,
  length(st.seat_number),
  st.seat_number,
  st.seat_id;

-- name: GetEventSales :one
-- GetEventSales returns what the seat map needs about an event: its status
-- (drafts are hidden by the service), its layout and its ticket limit.
SELECT
  event_id,
  event_status,
  layout_id,
  ticket_limit
FROM
  events
WHERE
  event_id = $1;

-- name: ListEventReleases :many
-- ListEventReleases returns the event's releases (price tiers), with the
-- price in cents.
SELECT
  release_id,
  release_name,
  release_type,
  (price * 100)::bigint AS price_cents
FROM
  releases
WHERE
  event_id = $1
ORDER BY
  release_id;

-- name: ListSectionTickets :many
-- ListSectionTickets returns the event's tickets for the seats of one
-- section. A seat with no ticket for this event has no row here.
SELECT
  t.ticket_id,
  t.seat_id,
  t.release_id,
  t.ticket_status
FROM
  tickets t
  JOIN seats st ON st.seat_id = t.seat_id
WHERE
  t.event_id = $1
  AND st.section_id = $2
ORDER BY
  t.seat_id;

-- name: ListSectionAvailability :many
-- ListSectionAvailability returns every section of the layout with how many
-- matching tickets are buyable now, how many of those need a presale code,
-- and their price range. Sections with none come back with 0 and NULLs.
--
-- The "buyable now" rule, the filters and quantity are all in the
-- buyable_tickets function (see its migration), shared with
-- ListBuyableTickets, so the map and the list can't disagree.
WITH
  per_section AS (
    SELECT
      b.section_id,
      count(*) AS available_tickets,
      count(*) FILTER (
        WHERE
          b.presale
      ) AS presale_tickets,
      min(b.price_cents)::bigint AS min_price,
      max(b.price_cents)::bigint AS max_price
    FROM
      buyable_tickets (
        sqlc.arg (event_id)::bigint,
        sqlc.arg (layout_id)::bigint,
        sqlc.arg (now)::timestamptz,
        sqlc.narg (min_price)::bigint,
        sqlc.narg (max_price)::bigint,
        sqlc.narg (release_type)::text,
        sqlc.arg (quantity)::int
      ) b
    GROUP BY
      b.section_id
  )
SELECT
  s.section_id,
  s.section_name,
  coalesce(p.available_tickets, 0)::bigint AS available_tickets,
  coalesce(p.presale_tickets, 0)::bigint AS presale_tickets,
  p.min_price,
  p.max_price
FROM
  sections s
  LEFT JOIN per_section p ON p.section_id = s.section_id
WHERE
  s.layout_id = sqlc.arg (layout_id)::bigint
ORDER BY
  s.section_name,
  s.section_id;

-- name: ListBuyableTickets :many
-- ListBuyableTickets returns one page of the tickets buyable now (the
-- buyable_tickets function, shared with ListSectionAvailability), sorted by
-- sort ('price', '-price' or 'best') with ticket_id as the tie-breaker, so
-- the order is total and paging never skips or repeats a ticket.
--
-- Paging is keyset ("seek") paging: instead of OFFSET, the after_* values
-- are the sort keys of the last ticket of the previous page, and the query
-- starts right after it. The reason is correctness: with OFFSET, a ticket
-- sold between two pages shifts the rows and one is skipped or repeated;
-- with keyset paging every ticket appears once. after_id NULL means the
-- first page.
--
-- It is NOT faster than OFFSET here: no index can return the rows in
-- order (the price is on releases, the rating on seats, "on sale now"
-- depends on the time, and the quantity filter counts the whole set), so
-- every page computes and sorts all the buyable tickets. Fine for the seed;
-- measured on an 80k-ticket event in Phase 2 (docs/api-design.md → Open
-- decisions). The repository accepts only the sorts listed above.
--
-- 'best' is the highest seat rating first (no rating counts as 0, i.e. last),
-- then the lowest price.
SELECT
  b.ticket_id,
  b.section_id,
  b.section_name,
  b.row_label,
  b.seat_number,
  b.seat_rating,
  b.rating_key,
  b.price_cents,
  b.presale,
  b.release_id,
  b.release_name,
  b.release_type
FROM
  buyable_tickets (
    sqlc.arg (event_id)::bigint,
    sqlc.arg (layout_id)::bigint,
    sqlc.arg (now)::timestamptz,
    sqlc.narg (min_price)::bigint,
    sqlc.narg (max_price)::bigint,
    sqlc.narg (release_type)::text,
    sqlc.arg (quantity)::int
  ) b
WHERE
  sqlc.narg (after_id)::bigint IS NULL
  OR CASE sqlc.arg (sort)::text
    WHEN 'price' THEN (b.price_cents, b.ticket_id) > (sqlc.narg (after_price)::bigint, sqlc.narg (after_id)::bigint)
    WHEN '-price' THEN (b.price_cents, b.ticket_id) < (sqlc.narg (after_price)::bigint, sqlc.narg (after_id)::bigint)
    WHEN 'best' THEN b.rating_key < sqlc.narg (after_rating)::int
    OR (
      b.rating_key = sqlc.narg (after_rating)::int
      AND (b.price_cents, b.ticket_id) > (sqlc.narg (after_price)::bigint, sqlc.narg (after_id)::bigint)
    )
    ELSE false -- an unknown sort returns nothing rather than a wrong page
  END
ORDER BY
  CASE
    WHEN sqlc.arg (sort)::text = 'price' THEN b.price_cents
  END ASC,
  CASE
    WHEN sqlc.arg (sort)::text = '-price' THEN b.price_cents
  END DESC,
  CASE
    WHEN sqlc.arg (sort)::text = '-price' THEN b.ticket_id
  END DESC,
  CASE
    WHEN sqlc.arg (sort)::text = 'best' THEN b.rating_key
  END DESC,
  CASE
    WHEN sqlc.arg (sort)::text = 'best' THEN b.price_cents
  END ASC,
  b.ticket_id ASC
LIMIT
  sqlc.arg (row_limit)::int;

-- name: ListEventsOpeningSoon :many
-- ListEventsOpeningSoon returns the events on sale (published or
-- postponed: a postponed event stays on sale) with a sale window (public or
-- presale) starting between from_time and to_time, with their layout. Used
-- by the worker to warm the cache before a sale opens.
SELECT DISTINCT
  e.event_id,
  e.layout_id
FROM
  events e
  JOIN releases r ON r.event_id = e.event_id
  JOIN release_windows w ON w.release_id = r.release_id
WHERE
  e.event_status IN ('published', 'postponed')
  AND w.starts_at >= sqlc.arg (from_time)
  AND w.starts_at <= sqlc.arg (to_time)
ORDER BY
  e.event_id;

-- name: ListEventSaleWindows :many
-- ListEventSaleWindows returns the sale windows of every release of the
-- event. The presale code itself is never read: only whether one is needed.
SELECT
  w.release_id,
  w.starts_at,
  w.ends_at,
  (w.presale_code IS NOT NULL)::boolean AS is_presale
FROM
  release_windows w
  JOIN releases r ON r.release_id = w.release_id
WHERE
  r.event_id = $1
ORDER BY
  w.starts_at,
  w.window_id;

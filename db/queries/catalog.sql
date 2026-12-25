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
-- in cents, how many of its tickets are still 'available', how many are
-- 'held' (in a fan's hold: they come back if it ends unpaid), and how many
-- it has in all (0: none created yet). The event page's sale status and
-- price range come from these counts and the windows, in Go
-- (catalog.saleStatus, Step 4 design 4.6); the first rule that holds wins:
-- 1. cancelled, or postponed (6.8 P3/P4: it sells nothing); 2. a public
-- window open now has available tickets →
-- on_sale; 3. only presale windows open now have available tickets →
-- presale; 4. a window open now has held tickets → all_held; 5. a window
-- opening later has available or held tickets, or a window open now or
-- later belongs to a release with no tickets at all yet → not_yet_on_sale;
-- 6. a window is open now or opens
-- later, and its releases' tickets are all sold → sold_out; 7. no windows at
-- all → not_yet_on_sale; 8. every window has closed → sales_ended.
-- The LEFT JOINs keep releases with no tickets at all (they count 0).
--
-- A ticket counts only if its seat is in the event's layout, the condition
-- the "buyable now" rule uses (ListSectionAvailability, ListBuyableTickets:
-- sec.layout_id = e.layout_id), so the counts and what can be bought can't
-- disagree (found in review, 2026-11-26). The database can't enforce that a
-- ticket's seat is in its event's layout (CLAUDE.md), so the rule is
-- written in each query, like the rest of "buyable now" (decided
-- 2026-11-21), and a database test checks this one.
SELECT
  r.release_id,
  (r.price * 100)::bigint AS price_cents,
  count(t.ticket_id) FILTER (
    WHERE
      t.ticket_status = 'available'
      AND sec.layout_id = e.layout_id
  ) AS available_tickets,
  count(t.ticket_id) FILTER (
    WHERE
      t.ticket_status = 'held'
      AND sec.layout_id = e.layout_id
  ) AS held_tickets,
  count(t.ticket_id) FILTER (
    WHERE
      sec.layout_id = e.layout_id
  ) AS total_tickets
FROM
  releases r
  JOIN events e ON e.event_id = r.event_id
  LEFT JOIN tickets t ON t.release_id = r.release_id
  LEFT JOIN seats st ON st.seat_id = t.seat_id
  LEFT JOIN sections sec ON sec.section_id = st.section_id
WHERE
  r.event_id = $1
GROUP BY
  r.release_id
ORDER BY
  r.release_id;

-- name: GetLayout :one
-- GetLayout returns one layout (a seating configuration of a venue). public
-- says whether fans may see it: an event fans can see (not a draft) uses it
-- (docs/api-design.md 6.5, decision 5). Organizers read their own layouts
-- whatever it says.
SELECT
  l.layout_id,
  l.venue_id,
  l.layout_name,
  l.image_path,
  EXISTS (
    SELECT 1 FROM events e
    WHERE e.layout_id = l.layout_id AND e.event_status <> 'draft'
  ) AS public
FROM
  layouts l
WHERE
  l.layout_id = $1;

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
-- The "buyable now" rule (open_releases and buyable below), the filters and
-- quantity are written twice: here and in ListBuyableTickets (decided
-- 2026-11-21: two copies for now, rather than a shared SQL function, which
-- sqlc 1.29 can't type without a workaround). A change to one must be made
-- to the other, and to the Go rule in service.go (seatStatus). Database
-- tests check all three agree: the summary's counts against the list, and
-- SQL against Go, including when a window opens or closes.
--   - the ticket is 'available' and the event is not cancelled;
--   - its seat is in the event's layout (events.layout_id, read in the query);
--   - its release has a window open at now: starts_at <= now < ends_at;
--   - it is a presale ticket when only presale windows are open (a public
--     window open at the same time wins).
-- Filters are optional: NULL means "no filter". quantity keeps only
-- sections with at least that many matching tickets (1 = no filter).
WITH
  open_releases AS (
    SELECT
      w.release_id,
      bool_or(w.presale_code IS NULL) AS public_open
    FROM
      release_windows w
      JOIN releases r ON r.release_id = w.release_id
    WHERE
      r.event_id = sqlc.arg (event_id)
      AND w.starts_at <= sqlc.arg (now)
      AND w.ends_at > sqlc.arg (now)
    GROUP BY
      w.release_id
  ),
  buyable AS (
    SELECT
      st.section_id,
      (r.price * 100)::bigint AS price_cents,
      NOT o.public_open AS presale
    FROM
      tickets t
      JOIN events e ON e.event_id = t.event_id
      JOIN releases r ON r.release_id = t.release_id
      JOIN open_releases o ON o.release_id = t.release_id
      JOIN seats st ON st.seat_id = t.seat_id
      JOIN sections sec ON sec.section_id = st.section_id
    WHERE
      t.event_id = sqlc.arg (event_id)
      -- The event's own layout, read here, never passed in: a cached copy
      -- of it could be out of date.
      AND sec.layout_id = e.layout_id
      AND t.ticket_status = 'available'
      -- Cancelled and postponed events sell nothing (6.8).
      AND e.event_status NOT IN ('cancelled', 'postponed')
      AND (
        sqlc.narg (min_price)::bigint IS NULL
        OR (r.price * 100)::bigint >= sqlc.narg (min_price)::bigint
      )
      AND (
        sqlc.narg (max_price)::bigint IS NULL
        OR (r.price * 100)::bigint <= sqlc.narg (max_price)::bigint
      )
      AND (
        sqlc.narg (release_type)::text IS NULL
        OR r.release_type = sqlc.narg (release_type)::text
      )
  ),
  per_section AS (
    SELECT
      section_id,
      count(*) AS available_tickets,
      count(*) FILTER (
        WHERE
          presale
      ) AS presale_tickets,
      min(price_cents)::bigint AS min_price,
      max(price_cents)::bigint AS max_price
    FROM
      buyable
    GROUP BY
      section_id
    HAVING
      count(*) >= sqlc.arg (quantity)::int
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
  s.layout_id = (
    SELECT
      ev.layout_id
    FROM
      events ev
    WHERE
      ev.event_id = sqlc.arg (event_id)
  )
ORDER BY
  s.section_name,
  s.section_id;

-- name: ListBuyableTickets :many
-- ListBuyableTickets returns one page of the tickets buyable now (the same
-- rule and filters as ListSectionAvailability, copied: see there; a
-- cancelled or postponed event has none, 6.8), sorted by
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
WITH
  open_releases AS (
    SELECT
      w.release_id,
      bool_or(w.presale_code IS NULL) AS public_open
    FROM
      release_windows w
      JOIN releases r ON r.release_id = w.release_id
    WHERE
      r.event_id = sqlc.arg (event_id)
      AND w.starts_at <= sqlc.arg (now)
      AND w.ends_at > sqlc.arg (now)
    GROUP BY
      w.release_id
  ),
  buyable AS (
    SELECT
      t.ticket_id,
      st.section_id,
      sec.section_name,
      st.row_label,
      st.seat_number,
      st.seat_rating,
      coalesce(st.seat_rating, 0)::int AS rating_key,
      (r.price * 100)::bigint AS price_cents,
      coalesce(NOT o.public_open, false)::boolean AS presale,
      r.release_id,
      r.release_name,
      r.release_type
    FROM
      tickets t
      JOIN events e ON e.event_id = t.event_id
      JOIN releases r ON r.release_id = t.release_id
      JOIN open_releases o ON o.release_id = t.release_id
      JOIN seats st ON st.seat_id = t.seat_id
      JOIN sections sec ON sec.section_id = st.section_id
    WHERE
      t.event_id = sqlc.arg (event_id)
      -- The event's own layout, read here, never passed in: a cached copy
      -- of it could be out of date.
      AND sec.layout_id = e.layout_id
      AND t.ticket_status = 'available'
      -- Cancelled and postponed events sell nothing (6.8).
      AND e.event_status NOT IN ('cancelled', 'postponed')
      AND (
        sqlc.narg (min_price)::bigint IS NULL
        OR (r.price * 100)::bigint >= sqlc.narg (min_price)::bigint
      )
      AND (
        sqlc.narg (max_price)::bigint IS NULL
        OR (r.price * 100)::bigint <= sqlc.narg (max_price)::bigint
      )
      AND (
        sqlc.narg (release_type)::text IS NULL
        OR r.release_type = sqlc.narg (release_type)::text
      )
  ),
  big_enough AS (
    SELECT
      section_id
    FROM
      buyable
    GROUP BY
      section_id
    HAVING
      count(*) >= sqlc.arg (quantity)::int
  )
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
  buyable b
  JOIN big_enough USING (section_id)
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
-- ListEventsOpeningSoon returns the events on sale (published: a
-- postponed event sells nothing since 6.8) with a sale window (public or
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
  e.event_status = 'published'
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

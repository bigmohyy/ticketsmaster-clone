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

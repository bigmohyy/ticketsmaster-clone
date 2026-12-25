-- Events on the organizer side (step 6, build step 3; docs/api-design.md
-- 6.6). An event belongs to one organization: every query filters by it,
-- so another organization's event is simply not found.

-- name: ListOrgEventsAsc :many
-- ListOrgEventsAsc returns the organization's events soonest first
-- (starts_at, then ID), after the cursor's (after_starts, after_id).
-- statuses narrows to those statuses; q is a substring of the name,
-- already escaped for LIKE; upcoming true keeps events whose end hasn't
-- passed, false those whose end has, NULL all. ListOrgEventsDesc is the
-- same, latest first.
SELECT
  e.event_id,
  e.starts_at
FROM
  events e
WHERE
  e.org_id = sqlc.arg (org_id)
  AND (sqlc.narg (statuses)::text[] IS NULL OR e.event_status = ANY (sqlc.narg (statuses)::text[]))
  AND (sqlc.narg (q)::text IS NULL OR e.event_name ILIKE '%' || sqlc.narg (q)::text || '%' ESCAPE '\')
  AND (sqlc.narg (upcoming)::boolean IS NULL OR (e.ends_at > now()) = sqlc.narg (upcoming)::boolean)
  AND (
    sqlc.narg (after_starts)::timestamptz IS NULL
    OR (e.starts_at, e.event_id) > (sqlc.narg (after_starts)::timestamptz, sqlc.arg (after_id)::bigint)
  )
ORDER BY
  e.starts_at,
  e.event_id
LIMIT
  sqlc.arg (row_limit);

-- name: ListOrgEventsDesc :many
SELECT
  e.event_id,
  e.starts_at
FROM
  events e
WHERE
  e.org_id = sqlc.arg (org_id)
  AND (sqlc.narg (statuses)::text[] IS NULL OR e.event_status = ANY (sqlc.narg (statuses)::text[]))
  AND (sqlc.narg (q)::text IS NULL OR e.event_name ILIKE '%' || sqlc.narg (q)::text || '%' ESCAPE '\')
  AND (sqlc.narg (upcoming)::boolean IS NULL OR (e.ends_at > now()) = sqlc.narg (upcoming)::boolean)
  AND (
    sqlc.narg (after_starts)::timestamptz IS NULL
    OR (e.starts_at, e.event_id) < (sqlc.narg (after_starts)::timestamptz, sqlc.arg (after_id)::bigint)
  )
ORDER BY
  e.starts_at DESC,
  e.event_id DESC
LIMIT
  sqlc.arg (row_limit);

-- name: GetOrgEvents :many
-- GetOrgEvents returns the organization's events of event_ids in the
-- organizer's shape (E7), in no set order: the list's page and a single
-- event alike.
SELECT
  e.event_id,
  e.event_name,
  e.event_status,
  e.starts_at,
  e.ends_at,
  e.ticket_limit,
  e.high_demand,
  e.created_at,
  e.updated_at,
  v.venue_id,
  v.venue_name,
  l.layout_id,
  l.layout_name,
  sc.subcategory_id,
  sc.subcategory_name,
  c.category_id,
  c.category_name,
  EXISTS (SELECT 1 FROM tickets t WHERE t.event_id = e.event_id) AS has_tickets
FROM
  events e
  JOIN venues v ON v.venue_id = e.venue_id
  JOIN layouts l ON l.layout_id = e.layout_id
  JOIN subcategories sc ON sc.subcategory_id = e.subcategory_id
  JOIN categories c ON c.category_id = sc.category_id
WHERE
  e.org_id = sqlc.arg (org_id)
  AND e.event_id = ANY (sqlc.arg (event_ids)::bigint[]);

-- name: ListEventsArtists :many
-- ListEventsArtists returns the artists of the organization's events of
-- event_ids, by event then name.
SELECT
  ea.event_id,
  a.artist_id,
  a.artist_name
FROM
  event_artists ea
  JOIN events e ON e.event_id = ea.event_id
  JOIN artists a ON a.artist_id = ea.artist_id
WHERE
  e.org_id = sqlc.arg (org_id)
  AND ea.event_id = ANY (sqlc.arg (event_ids)::bigint[])
ORDER BY
  ea.event_id,
  a.artist_name,
  a.artist_id;

-- name: LockOrgEvent :one
-- LockOrgEvent locks one of the organization's events for a change (FOR
-- UPDATE: a ticket's insert, whose foreign key takes FOR KEY SHARE, waits
-- for it) and returns its fields.
SELECT
  event_id,
  event_name,
  event_status,
  venue_id,
  layout_id,
  subcategory_id,
  starts_at,
  ends_at,
  ticket_limit,
  high_demand
FROM
  events
WHERE
  event_id = sqlc.arg (event_id)
  AND org_id = sqlc.arg (org_id)
FOR UPDATE;

-- name: EventHasTickets :one
SELECT EXISTS (SELECT 1 FROM tickets WHERE event_id = $1);

-- name: EventHasHolds :one
-- EventHasHolds says whether any hold, of any status, points to the event:
-- a draft that was published before keeps them (and their payments), and
-- holds.event_id is ON DELETE RESTRICT.
SELECT EXISTS (SELECT 1 FROM holds WHERE event_id = $1);

-- name: OrgLayoutVenue :one
-- OrgLayoutVenue returns the venue of one of the organization's layouts;
-- no row when it isn't theirs. FOR KEY SHARE, the lock the event's foreign
-- key would take anyway, taken now: a layout's deletion (FOR UPDATE) that
-- holds it first makes this wait and then find no row (404), and one that
-- comes after waits for this transaction, then sees the event (409
-- layout_in_use). Never a foreign key error at the insert.
SELECT
  venue_id
FROM
  layouts
WHERE
  layout_id = sqlc.arg (layout_id)
  AND org_id = sqlc.arg (org_id)
FOR KEY SHARE;

-- name: SubcategoryExists :one
SELECT EXISTS (SELECT 1 FROM subcategories WHERE subcategory_id = $1);

-- name: CountArtists :one
-- CountArtists counts how many of artist_ids exist (the caller passes them
-- without repeats).
SELECT
  count(*)::bigint
FROM
  artists
WHERE
  artist_id = ANY (sqlc.arg (artist_ids)::bigint[]);

-- name: MatchesOutsideEvent :many
-- MatchesOutsideEvent returns the event's matches that start before
-- starts_at or end after ends_at (the first 100, with how many there are):
-- the event's times must contain its matches (D9).
SELECT
  match_id,
  count(*) OVER ()::int AS total
FROM
  event_matches
WHERE
  event_id = sqlc.arg (event_id)
  AND (
    starts_at < sqlc.arg (starts_at)::timestamptz
    OR ends_at > sqlc.arg (ends_at)::timestamptz
  )
ORDER BY
  match_id
LIMIT
  100;

-- name: InsertEvent :one
INSERT INTO
  events (
    org_id, venue_id, layout_id, subcategory_id, event_name, ticket_limit, high_demand,
    starts_at, ends_at, created_by, updated_by
  )
VALUES
  (
    sqlc.arg (org_id),
    sqlc.arg (venue_id),
    sqlc.arg (layout_id),
    sqlc.arg (subcategory_id),
    sqlc.arg (event_name),
    sqlc.arg (ticket_limit),
    sqlc.arg (high_demand),
    sqlc.arg (starts_at),
    sqlc.arg (ends_at),
    sqlc.arg (user_id),
    sqlc.arg (user_id)
  )
RETURNING
  event_id;

-- name: UpdateEvent :exec
-- UpdateEvent saves an event's fields (the caller locked it and merged the
-- change).
UPDATE events
SET
  event_name = sqlc.arg (event_name),
  venue_id = sqlc.arg (venue_id),
  layout_id = sqlc.arg (layout_id),
  subcategory_id = sqlc.arg (subcategory_id),
  ticket_limit = sqlc.arg (ticket_limit),
  high_demand = sqlc.arg (high_demand),
  starts_at = sqlc.arg (starts_at),
  ends_at = sqlc.arg (ends_at),
  updated_by = sqlc.arg (user_id),
  updated_at = now()
WHERE
  event_id = sqlc.arg (event_id);

-- name: DeleteEventArtists :exec
DELETE FROM event_artists
WHERE
  event_id = $1;

-- name: InsertEventArtists :exec
INSERT INTO
  event_artists (event_id, artist_id)
SELECT
  sqlc.arg (event_id),
  a
FROM
  unnest(sqlc.arg (artist_ids)::bigint[]) AS a;

-- name: DeleteEventReleases :exec
-- DeleteEventReleases deletes a draft's releases and, through ON DELETE
-- CASCADE, their windows (E8).
DELETE FROM releases
WHERE
  event_id = $1;

-- name: DeleteEvent :exec
DELETE FROM events
WHERE
  event_id = $1;

-- name: ListSubcategories :many
-- ListSubcategories returns every subcategory with its category, by
-- category name then subcategory name (the event form's picker, E9).
SELECT
  c.category_id,
  c.category_name,
  sc.subcategory_id,
  sc.subcategory_name
FROM
  subcategories sc
  JOIN categories c ON c.category_id = sc.category_id
ORDER BY
  c.category_name,
  c.category_id,
  sc.subcategory_name,
  sc.subcategory_id;

-- name: ListArtists :many
-- ListArtists returns artists by name (lowered, trimmed), then ID, after
-- the cursor's (sort_key, artist_id); q is a substring of the name,
-- already escaped for LIKE (E9).
SELECT
  artist_id,
  artist_name,
  lower(btrim(artist_name))::text AS sort_key
FROM
  artists
WHERE
  (sqlc.narg (q)::text IS NULL OR artist_name ILIKE '%' || sqlc.narg (q)::text || '%' ESCAPE '\')
  AND (
    sqlc.narg (after_key)::text IS NULL
    OR (lower(btrim(artist_name)), artist_id) > (sqlc.narg (after_key)::text, sqlc.arg (after_id)::bigint)
  )
ORDER BY
  lower(btrim(artist_name)),
  artist_id
LIMIT
  sqlc.arg (row_limit);

-- name: ListCities :many
-- ListCities is ListArtists for cities, with their country (venue
-- creation's picker, E9).
SELECT
  city_id,
  city_name,
  country,
  lower(btrim(city_name))::text AS sort_key
FROM
  cities
WHERE
  (sqlc.narg (q)::text IS NULL OR city_name ILIKE '%' || sqlc.narg (q)::text || '%' ESCAPE '\')
  AND (
    sqlc.narg (after_key)::text IS NULL
    OR (lower(btrim(city_name)), city_id) > (sqlc.narg (after_key)::text, sqlc.arg (after_id)::bigint)
  )
ORDER BY
  lower(btrim(city_name)),
  city_id
LIMIT
  sqlc.arg (row_limit);

-- name: EventHasSales :one
-- EventHasSales says whether any ticket of the event was ever sold: one is
-- sold now, or a sale row exists (a refunded order keeps its tickets valid
-- until Phase 4, 5.5e). An unpublish then makes the event postponed, not a
-- draft (6.8 P3/P4).
SELECT
  (
    EXISTS (
      SELECT
        1
      FROM
        tickets t
      WHERE
        t.event_id = sqlc.arg (event_id)
        AND t.ticket_status = 'sold'
    )
    OR EXISTS (
      SELECT
        1
      FROM
        ticket_orders o
        JOIN tickets t ON t.ticket_id = o.ticket_id
      WHERE
        t.event_id = sqlc.arg (event_id)
    )
  )::boolean;

-- name: EventPublishable :one
-- EventPublishable says, by Postgres's clock like the windows (5b review,
-- item 3), whether the event's start is still ahead (starts_ahead) and
-- whether it has a release with a window that hasn't ended and at least
-- one ticket (sellable; 6.8 P2, D14). The clock is statement_timestamp():
-- this runs after the event's FOR UPDATE, and now() would be the
-- transaction's start, before any wait for that lock.
SELECT
  e.starts_at > statement_timestamp() AS starts_ahead,
  EXISTS (
    SELECT
      1
    FROM
      releases r
    WHERE
      r.event_id = sqlc.arg (event_id)
      AND EXISTS (
        SELECT
          1
        FROM
          release_windows w
        WHERE
          w.release_id = r.release_id
          AND w.ends_at > statement_timestamp()
      )
      AND EXISTS (
        SELECT
          1
        FROM
          tickets t
        WHERE
          t.release_id = r.release_id
      )
  )::boolean AS sellable
FROM
  events e
WHERE
  e.event_id = sqlc.arg (event_id);

-- name: SetEventStatus :exec
UPDATE events
SET
  event_status = sqlc.arg (event_status),
  updated_by = sqlc.arg (user_id),
  updated_at = now()
WHERE
  event_id = sqlc.arg (event_id);

-- name: LayoutSectionIDs :many
-- LayoutSectionIDs returns a layout's sections, whose cached entries go
-- with the layout's when its visibility may change (publish, unpublish).
SELECT
  section_id
FROM
  sections
WHERE
  layout_id = sqlc.arg (layout_id)
ORDER BY
  section_id;

-- Venues on the organizer side (step 6, build step 2; docs/api-design.md
-- 6.5). Venues are shared (D5): every organization sees every venue, and
-- only the one that created it (created_by_org) edits it (V2).

-- name: ListVenues :many
-- ListVenues returns venues sorted by name (ignoring case and outer
-- spaces), then ID, after the cursor's (sort_key, venue_id). q is a
-- substring of the name, already escaped for LIKE ('\' escapes); city_id
-- narrows to one city. Both are optional.
SELECT
  v.venue_id,
  v.venue_name,
  v.venue_details,
  v.created_by_org,
  v.created_at,
  v.updated_at,
  c.city_id,
  c.city_name,
  c.country,
  lower(btrim(v.venue_name))::text AS sort_key
FROM
  venues v
  JOIN cities c ON c.city_id = v.city_id
WHERE
  (sqlc.narg (q)::text IS NULL OR v.venue_name ILIKE '%' || sqlc.narg (q)::text || '%' ESCAPE '\')
  AND (sqlc.narg (city_id)::bigint IS NULL OR v.city_id = sqlc.narg (city_id)::bigint)
  AND (
    sqlc.narg (after_key)::text IS NULL
    OR (lower(btrim(v.venue_name)), v.venue_id) > (sqlc.narg (after_key)::text, sqlc.arg (after_id)::bigint)
  )
ORDER BY
  lower(btrim(v.venue_name)),
  v.venue_id
LIMIT
  sqlc.arg (row_limit);

-- name: GetVenue :one
SELECT
  v.venue_id,
  v.venue_name,
  v.venue_details,
  v.created_by_org,
  v.created_at,
  v.updated_at,
  c.city_id,
  c.city_name,
  c.country
FROM
  venues v
  JOIN cities c ON c.city_id = v.city_id
WHERE
  v.venue_id = $1;

-- name: LockVenue :one
-- LockVenue reads a venue for a change, holding its row until the
-- transaction ends.
SELECT
  venue_id,
  venue_name,
  city_id,
  venue_details,
  created_by_org
FROM
  venues
WHERE
  venue_id = $1
FOR UPDATE;

-- name: CityExists :one
SELECT EXISTS (SELECT 1 FROM cities WHERE city_id = $1);

-- name: InsertVenue :one
-- InsertVenue creates a venue, or nothing when one with the same name
-- (ignoring case and outer spaces) exists in the city: no row then. A
-- concurrent insert of the same venue makes this one wait for it; if it
-- commits, nothing is inserted (V1).
INSERT INTO
  venues (venue_name, city_id, venue_details, created_by_org, created_by, updated_by)
VALUES
  (
    sqlc.arg (venue_name),
    sqlc.arg (city_id),
    sqlc.arg (venue_details),
    sqlc.arg (org_id),
    sqlc.arg (user_id),
    sqlc.arg (user_id)
  )
ON CONFLICT DO NOTHING
RETURNING
  venue_id;

-- name: FindVenueByName :one
-- FindVenueByName returns the venue a name means in a city, the way the
-- unique index compares them.
SELECT
  venue_id
FROM
  venues
WHERE
  city_id = sqlc.arg (city_id)
  AND lower(btrim(venue_name)) = lower(btrim(sqlc.arg (venue_name)::text));

-- name: UpdateVenue :exec
UPDATE venues
SET
  venue_name = sqlc.arg (venue_name),
  city_id = sqlc.arg (city_id),
  venue_details = sqlc.arg (venue_details),
  updated_by = sqlc.arg (user_id),
  updated_at = now()
WHERE
  venue_id = sqlc.arg (venue_id);

-- Layouts on the organizer side (step 6, build step 2; docs/api-design.md
-- 6.5). A layout belongs to one organization (V3): every query filters by
-- it, so another organization's layout is simply not found.

-- name: VenueExists :one
SELECT EXISTS (SELECT 1 FROM venues WHERE venue_id = $1);

-- name: ListOrgVenueLayouts :many
-- ListOrgVenueLayouts returns the organization's layouts at a venue, oldest
-- first, with their size, whether an event uses them (in_use) and whether
-- their seats may still be replaced (editable: no event using them has a
-- ticket and none is published, i.e. not a draft, D6).
SELECT
  l.layout_id,
  l.layout_name,
  l.image_path,
  l.created_at,
  l.updated_at,
  (SELECT count(*) FROM sections s WHERE s.layout_id = l.layout_id)::bigint AS section_count,
  (
    SELECT count(*) FROM seats st JOIN sections s ON s.section_id = st.section_id
    WHERE s.layout_id = l.layout_id
  )::bigint AS seat_count,
  EXISTS (SELECT 1 FROM events e WHERE e.layout_id = l.layout_id) AS in_use,
  NOT EXISTS (
    SELECT 1 FROM events e
    WHERE
      e.layout_id = l.layout_id
      AND (
        e.event_status <> 'draft'
        OR EXISTS (SELECT 1 FROM tickets t WHERE t.event_id = e.event_id)
      )
  ) AS editable
FROM
  layouts l
WHERE
  l.org_id = sqlc.arg (org_id)
  AND l.venue_id = sqlc.arg (venue_id)
ORDER BY
  l.layout_id;

-- name: InsertLayout :one
INSERT INTO
  layouts (org_id, venue_id, layout_name, image_path, created_by, updated_by)
VALUES
  (
    sqlc.arg (org_id),
    sqlc.arg (venue_id),
    sqlc.arg (layout_name),
    sqlc.arg (image_path),
    sqlc.arg (user_id),
    sqlc.arg (user_id)
  )
RETURNING
  layout_id;

-- name: InsertSections :many
-- InsertSections creates a layout's sections in one statement and returns
-- each one's ID with its name.
INSERT INTO
  sections (layout_id, section_name)
SELECT
  sqlc.arg (layout_id),
  n
FROM
  unnest(sqlc.arg (names)::text[]) AS n
RETURNING
  section_id,
  section_name;

-- name: InsertSeats :copyfrom
INSERT INTO
  seats (section_id, row_label, seat_number, seat_rating)
VALUES
  ($1, $2, $3, $4);

-- name: OrgLayoutExists :one
SELECT EXISTS (SELECT 1 FROM layouts WHERE layout_id = sqlc.arg (layout_id) AND org_id = sqlc.arg (org_id));

-- name: LockOrgLayout :one
-- LockOrgLayout locks one of the organization's layouts for a change
-- (FOR UPDATE): a replacement of its seats (D6) or its deletion. An
-- event's creation (its foreign key takes FOR KEY SHARE) waits for it.
SELECT
  layout_id,
  venue_id
FROM
  layouts
WHERE
  layout_id = sqlc.arg (layout_id)
  AND org_id = sqlc.arg (org_id)
FOR UPDATE;

-- name: LayoutHasTickets :one
-- LayoutHasTickets says whether any event using the layout has a ticket:
-- its seats can't be replaced then (D6).
SELECT EXISTS (
  SELECT 1 FROM events e JOIN tickets t ON t.event_id = e.event_id
  WHERE e.layout_id = $1
);

-- name: LayoutPublished :one
-- LayoutPublished says whether an event fans can see (not a draft) uses the
-- layout: its seats can't be replaced then either, tickets or not (D6), so
-- the seat map fans see (cached 24 h) never changes under them.
SELECT EXISTS (
  SELECT 1 FROM events
  WHERE layout_id = $1 AND event_status <> 'draft'
);

-- name: LayoutInUse :one
SELECT EXISTS (SELECT 1 FROM events WHERE layout_id = $1);

-- name: DeleteLayoutSections :many
-- DeleteLayoutSections deletes a layout's sections and, through ON DELETE
-- CASCADE, their seats; each seat's deletion is checked against
-- tickets.seat_id (ON DELETE RESTRICT) through tickets_seat_id_idx.
DELETE FROM sections
WHERE
  layout_id = $1
RETURNING
  section_id;

-- name: UpdateLayout :one
-- UpdateLayout changes one of the organization's layouts' name and image;
-- no row when it isn't theirs.
UPDATE layouts
SET
  layout_name = sqlc.arg (layout_name),
  image_path = sqlc.arg (image_path),
  updated_by = sqlc.arg (user_id),
  updated_at = now()
WHERE
  layout_id = sqlc.arg (layout_id)
  AND org_id = sqlc.arg (org_id)
RETURNING
  layout_id;

-- name: TouchLayout :exec
UPDATE layouts
SET
  updated_by = sqlc.arg (user_id),
  updated_at = now()
WHERE
  layout_id = sqlc.arg (layout_id);

-- name: DeleteLayout :exec
DELETE FROM layouts
WHERE
  layout_id = $1;

-- name: GetOrgLayout :one
-- GetOrgLayout reads one of the organization's layouts' own fields.
SELECT
  layout_id,
  venue_id,
  layout_name,
  image_path
FROM
  layouts
WHERE
  layout_id = sqlc.arg (layout_id)
  AND org_id = sqlc.arg (org_id);

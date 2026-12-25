-- Releases and seat assignment on the organizer side (step 6, build step
-- 4; docs/api-design.md 6.7). A release belongs to an event of one
-- organization: every query reaching a release from the URL filters by the
-- organization, so another organization's release is simply not found.
--
-- Lock order, every write: event → layout → release → tickets by ticket
-- ID (6.7).

-- name: LockOrgEventShare :one
-- LockOrgEventShare locks one of the organization's events FOR SHARE (event
-- PATCH and delete take FOR UPDATE and wait; a fan's hold takes FOR KEY
-- SHARE and doesn't) and returns what release writes check.
SELECT
  event_id,
  event_status,
  layout_id,
  ticket_limit
FROM
  events
WHERE
  event_id = sqlc.arg (event_id)
  AND org_id = sqlc.arg (org_id)
FOR SHARE;

-- name: LockOrgEventForReleaseCreate :one
-- LockOrgEventForReleaseCreate locks one of the organization's events FOR
-- NO KEY UPDATE for a release's creation: two creates run one after the
-- other, so the 100-release cap is exact; event PATCH and delete (FOR
-- UPDATE) and assignment (FOR SHARE) wait too, but a fan's hold (its
-- foreign key's FOR KEY SHARE) doesn't.
SELECT
  event_id,
  event_status,
  layout_id,
  ticket_limit
FROM
  events
WHERE
  event_id = sqlc.arg (event_id)
  AND org_id = sqlc.arg (org_id)
FOR NO KEY UPDATE;

-- name: OrgReleaseEvent :one
-- OrgReleaseEvent returns the event of one of the organization's releases,
-- unlocked: the caller then locks the event, and the release under it
-- (LockRelease*), which reads it again.
SELECT
  r.event_id
FROM
  releases r
  JOIN events e ON e.event_id = r.event_id
WHERE
  r.release_id = sqlc.arg (release_id)
  AND e.org_id = sqlc.arg (org_id);

-- name: LockLayoutShare :one
-- LockLayoutShare locks a layout FOR SHARE: a replacement of its seats
-- (FOR UPDATE) waits until the assignment ends, and the assignment's seat
-- checks, made after this lock, see the layout's current seats.
SELECT
  layout_id
FROM
  layouts
WHERE
  layout_id = $1
FOR SHARE;

-- name: LockReleaseShare :one
-- LockReleaseShare locks a release of the event FOR SHARE (assignment's
-- target): its PATCH and delete (FOR UPDATE) wait.
SELECT
  release_id
FROM
  releases
WHERE
  release_id = sqlc.arg (release_id)
  AND event_id = sqlc.arg (event_id)
FOR SHARE;

-- name: LockReleaseUpdate :one
-- LockReleaseUpdate locks a release of the event FOR UPDATE (its PATCH and
-- delete) and returns its fields.
SELECT
  release_id,
  release_name,
  release_type,
  (price * 100)::bigint AS price_cents,
  per_fan_limit
FROM
  releases
WHERE
  release_id = sqlc.arg (release_id)
  AND event_id = sqlc.arg (event_id)
FOR UPDATE;

-- name: CountEventReleases :one
SELECT count(*) FROM releases WHERE event_id = $1;

-- name: InsertRelease :one
INSERT INTO
  releases (event_id, release_name, release_type, price, per_fan_limit, created_by, updated_by)
VALUES
  (
    sqlc.arg (event_id),
    sqlc.arg (release_name),
    sqlc.arg (release_type),
    sqlc.arg (price_cents)::bigint / 100.0,
    sqlc.narg (per_fan_limit),
    sqlc.arg (user_id),
    sqlc.arg (user_id)
  )
RETURNING
  release_id;

-- name: UpdateRelease :exec
UPDATE releases
SET
  release_name = sqlc.arg (release_name),
  release_type = sqlc.arg (release_type),
  price = sqlc.arg (price_cents)::bigint / 100.0,
  per_fan_limit = sqlc.narg (per_fan_limit),
  updated_by = sqlc.arg (user_id),
  updated_at = now()
WHERE
  release_id = sqlc.arg (release_id);

-- name: ListOrgReleases :many
-- ListOrgReleases returns releases in the organizer's shape (R9) with their
-- ticket counts: an event's (event_id set) or one release (release_id
-- set), always of the organization, oldest first.
SELECT
  r.release_id,
  r.event_id,
  r.release_name,
  r.release_type,
  (r.price * 100)::bigint AS price_cents,
  r.per_fan_limit,
  r.created_at,
  r.updated_at,
  coalesce(c.available, 0)::bigint AS available,
  coalesce(c.held, 0)::bigint AS held,
  coalesce(c.sold, 0)::bigint AS sold
FROM
  releases r
  JOIN events e ON e.event_id = r.event_id
  LEFT JOIN LATERAL (
    SELECT
      count(*) FILTER (WHERE t.ticket_status = 'available') AS available,
      count(*) FILTER (WHERE t.ticket_status = 'held') AS held,
      count(*) FILTER (WHERE t.ticket_status = 'sold') AS sold
    FROM
      tickets t
    WHERE
      t.release_id = r.release_id
  ) c ON TRUE
WHERE
  e.org_id = sqlc.arg (org_id)
  AND (sqlc.narg (event_id)::bigint IS NULL OR r.event_id = sqlc.narg (event_id)::bigint)
  AND (sqlc.narg (release_id)::bigint IS NULL OR r.release_id = sqlc.narg (release_id)::bigint)
ORDER BY
  r.created_at,
  r.release_id;

-- name: ListReleasesWindows :many
-- ListReleasesWindows returns the windows of release_ids, by release then
-- start.
SELECT
  window_id,
  release_id,
  starts_at,
  ends_at,
  presale_code
FROM
  release_windows
WHERE
  release_id = ANY (sqlc.arg (release_ids)::bigint[])
ORDER BY
  release_id,
  starts_at,
  window_id;

-- name: LockReleaseTickets :many
-- LockReleaseTickets locks every ticket of a release, by ticket ID (the
-- order holds use), and returns their status: the delete and a type
-- change check them under the lock (D12).
SELECT
  ticket_id,
  ticket_status
FROM
  tickets
WHERE
  release_id = $1
ORDER BY
  ticket_id
FOR UPDATE;

-- name: DeleteAvailableReleaseTickets :many
-- DeleteAvailableReleaseTickets deletes a release's available tickets (their
-- seats go back to no ticket) and returns their sections, once each, for
-- the cache.
WITH
  deleted AS (
    DELETE FROM tickets
    WHERE
      release_id = $1
      AND ticket_status = 'available'
    RETURNING
      seat_id
  )
SELECT DISTINCT
  s.section_id
FROM
  deleted d
  JOIN seats s ON s.seat_id = d.seat_id;

-- name: DeleteRelease :exec
-- DeleteRelease deletes a release; its windows go by ON DELETE CASCADE. A
-- ticket still in it (tickets' foreign key, ON DELETE RESTRICT) refuses it.
DELETE FROM releases
WHERE
  release_id = $1;

-- name: CountAssignmentSeats :one
-- CountAssignmentSeats counts, among the layout's seats, those in seat_ids
-- (in_layout: fewer than given means some aren't in the layout) and the
-- distinct seats of seat_ids and section_ids together (total, R3's cap),
-- without reading them.
SELECT
  count(*) FILTER (WHERE s.seat_id = ANY (sqlc.arg (seat_ids)::bigint[]))::bigint AS in_layout,
  count(*)::bigint AS total
FROM
  seats s
  JOIN sections sec ON sec.section_id = s.section_id
WHERE
  sec.layout_id = sqlc.arg (layout_id)
  AND (
    s.seat_id = ANY (sqlc.arg (seat_ids)::bigint[])
    OR s.section_id = ANY (sqlc.arg (section_ids)::bigint[])
  );

-- name: CountLayoutSections :one
-- CountLayoutSections counts how many of section_ids (no repeats) are the
-- layout's.
SELECT count(*) FROM sections WHERE layout_id = sqlc.arg (layout_id) AND section_id = ANY (sqlc.arg (section_ids)::bigint[]);

-- name: ListAssignmentSeats :many
-- ListAssignmentSeats returns the layout's seats in seat_ids or in
-- section_ids, by seat ID, with their sections.
SELECT
  s.seat_id,
  s.section_id
FROM
  seats s
  JOIN sections sec ON sec.section_id = s.section_id
WHERE
  sec.layout_id = sqlc.arg (layout_id)
  AND (
    s.seat_id = ANY (sqlc.arg (seat_ids)::bigint[])
    OR s.section_id = ANY (sqlc.arg (section_ids)::bigint[])
  )
ORDER BY
  s.seat_id;

-- name: LockSeatTickets :many
-- LockSeatTickets locks the event's tickets of seat_ids, by ticket ID (the
-- order holds use), and returns them. A ticket deleted while this waited
-- is left out: its seat counts as having no ticket.
SELECT
  ticket_id,
  seat_id,
  release_id,
  ticket_status
FROM
  tickets
WHERE
  event_id = sqlc.arg (event_id)
  AND seat_id = ANY (sqlc.arg (seat_ids)::bigint[])
ORDER BY
  ticket_id
FOR UPDATE;

-- name: InsertSeatTickets :many
-- InsertSeatTickets creates an available ticket of the release for each of
-- seat_ids, in seat ID order (two assignments with overlapping new seats
-- then wait in the same order, 6.7), and returns the seats it created. A
-- seat that got a ticket meanwhile (another assignment committed it) is
-- skipped: fewer rows back, and the caller runs its transaction again.
INSERT INTO
  tickets (event_id, seat_id, release_id)
SELECT
  sqlc.arg (event_id),
  s.seat_id,
  sqlc.arg (release_id)
FROM
  unnest(sqlc.arg (seat_ids)::bigint[]) AS s (seat_id)
ORDER BY
  s.seat_id
ON CONFLICT (event_id, seat_id) DO NOTHING
RETURNING
  seat_id;

-- name: MoveTickets :execrows
-- MoveTickets moves the given tickets (locked, available) to the release.
UPDATE tickets
SET
  release_id = sqlc.arg (release_id),
  updated_at = now()
WHERE
  ticket_id = ANY (sqlc.arg (ticket_ids)::bigint[])
  AND ticket_status = 'available';

-- name: OrgEventExists :one
SELECT EXISTS (SELECT 1 FROM events WHERE event_id = sqlc.arg (event_id) AND org_id = sqlc.arg (org_id));

-- name: ReleasesAboveTicketLimit :many
-- ReleasesAboveTicketLimit lists the event's releases whose per_fan_limit
-- is above ticket_limit (an event PATCH lowering its ticket_limit, 6.8 F2),
-- by ID. Release creates and PATCHes lock the event (FOR NO KEY UPDATE,
-- FOR SHARE), so under the PATCH's FOR UPDATE none can change meanwhile.
SELECT
  release_id
FROM
  releases
WHERE
  event_id = sqlc.arg (event_id)
  AND per_fan_limit > sqlc.arg (ticket_limit)::int
ORDER BY
  release_id;

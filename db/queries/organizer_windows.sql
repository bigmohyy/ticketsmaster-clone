-- name: LockOrgEventForWindow :one
-- LockOrgEventForWindow locks one of the organization's events FOR SHARE
-- for a window change (6.8, 5a) and returns what the window checks: an
-- event PATCH (FOR UPDATE) waits, so a window's end and the event's end
-- are compared on the event's current times (W1, W3).
SELECT
  event_status,
  ends_at
FROM
  events
WHERE
  event_id = sqlc.arg (event_id)
  AND org_id = sqlc.arg (org_id)
FOR SHARE;

-- name: LockReleaseForWindows :one
-- LockReleaseForWindows locks a release of the event FOR NO KEY UPDATE for
-- a window add or delete: two of them run one after the other, so the cap
-- of 20 is exact (W5) and a window is deleted once. Gone → no row.
SELECT
  release_id
FROM
  releases
WHERE
  release_id = sqlc.arg (release_id)
  AND event_id = sqlc.arg (event_id)
FOR NO KEY UPDATE;

-- name: CountReleaseWindows :one
SELECT
  count(*)::int
FROM
  release_windows
WHERE
  release_id = sqlc.arg (release_id);

-- name: InsertWindow :one
-- InsertWindow adds a window; starts_at null opens it now (Postgres's
-- clock when the insert runs, after the event's and the release's locks;
-- now() would be the transaction's start, before any wait). A presale code another release of the event uses fails with
-- 23P01 (release_windows_presale_code_one_release).
INSERT INTO
  release_windows (
    release_id,
    event_id,
    starts_at,
    ends_at,
    presale_code,
    created_by,
    updated_by
  )
VALUES
  (
    sqlc.arg (release_id),
    sqlc.arg (event_id),
    COALESCE(sqlc.narg (starts_at)::timestamptz, statement_timestamp()),
    sqlc.arg (ends_at),
    sqlc.narg (presale_code),
    sqlc.arg (user_id),
    sqlc.arg (user_id)
  )
RETURNING
  window_id,
  starts_at,
  ends_at,
  presale_code;

-- name: OrgWindow :one
-- OrgWindow returns the release and event of one of the organization's
-- windows, unlocked: the caller then locks the event and deletes the
-- window by its ID and release.
SELECT
  w.release_id,
  w.event_id
FROM
  release_windows w
  JOIN events e ON e.event_id = w.event_id
WHERE
  w.window_id = sqlc.arg (window_id)
  AND e.org_id = sqlc.arg (org_id);

-- name: DeleteWindow :execrows
DELETE FROM release_windows
WHERE
  window_id = sqlc.arg (window_id)
  AND release_id = sqlc.arg (release_id);

-- name: ReleaseSectionIDs :many
-- ReleaseSectionIDs returns the sections of a release's tickets, whose
-- cached ticket lists a window change makes stale.
SELECT DISTINCT
  s.section_id
FROM
  tickets t
  JOIN seats s ON s.seat_id = t.seat_id
WHERE
  t.release_id = sqlc.arg (release_id)
ORDER BY
  s.section_id;

-- name: WindowsEndingAfter :many
-- WindowsEndingAfter returns the event's windows that end after ends_at
-- (the first 100, with how many there are): an event PATCH moving its end
-- earlier than them is refused (W3).
SELECT
  window_id,
  count(*) OVER ()::int AS total
FROM
  release_windows
WHERE
  event_id = sqlc.arg (event_id)
  AND ends_at > sqlc.arg (ends_at)
ORDER BY
  window_id
LIMIT
  100;

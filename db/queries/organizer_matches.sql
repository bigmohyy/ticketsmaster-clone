-- name: LockOrgEventForMatch :one
-- LockOrgEventForMatch locks one of the organization's events FOR NO KEY
-- UPDATE for a match change (6.9): match changes of one event run one after
-- the other (the 500 limit and team_busy are exact), an event PATCH (FOR
-- UPDATE) waits, and fans' claims (FOR KEY SHARE) don't. It returns what
-- the match checks need; the clock they use is read after it
-- (StatementTime), so a wait for the lock doesn't leave it behind.
SELECT
  event_status,
  subcategory_id,
  starts_at,
  ends_at
FROM
  events
WHERE
  event_id = sqlc.arg (event_id)
  AND org_id = sqlc.arg (org_id)
FOR NO KEY UPDATE;

-- name: StatementTime :one
-- StatementTime is Postgres's clock when this statement starts: run right
-- after a lock, it is the time the lock was taken, where now() would be
-- the transaction's start, before any wait (6.9, build step 6 fixes).
SELECT
  statement_timestamp()::timestamptz;

-- name: OrgMatchEvent :one
-- OrgMatchEvent returns the event of one of the organization's matches,
-- unlocked: the caller then locks the event and re-reads the match.
SELECT
  m.event_id
FROM
  event_matches m
  JOIN events e ON e.event_id = m.event_id
WHERE
  m.match_id = sqlc.arg (match_id)
  AND e.org_id = sqlc.arg (org_id);

-- name: GetEventMatch :one
-- GetEventMatch reads a match of the event (under the event's lock).
SELECT
  match_id,
  team1_id,
  team2_id,
  starts_at,
  ends_at
FROM
  event_matches
WHERE
  match_id = sqlc.arg (match_id)
  AND event_id = sqlc.arg (event_id);

-- name: LockTeams :many
-- LockTeams reads the teams of team_ids FOR KEY SHARE (a team can't be
-- deleted while the match naming it is written) with their subcategory.
SELECT
  team_id,
  subcategory_id
FROM
  teams
WHERE
  team_id = ANY (sqlc.arg (team_ids)::bigint[])
FOR KEY SHARE;

-- name: CountEventMatches :one
SELECT
  count(*)::int
FROM
  event_matches
WHERE
  event_id = sqlc.arg (event_id);

-- name: TeamBusyMatches :many
-- TeamBusyMatches returns the event's matches (but exclude_id) where one of
-- team_ids plays and whose times overlap [starts_at, ends_at): half-open,
-- so back-to-back matches don't clash (G3). At most 100 IDs.
SELECT
  match_id
FROM
  event_matches
WHERE
  event_id = sqlc.arg (event_id)
  AND match_id <> sqlc.arg (exclude_id)
  AND (
    team1_id = ANY (sqlc.arg (team_ids)::bigint[])
    OR team2_id = ANY (sqlc.arg (team_ids)::bigint[])
  )
  AND starts_at < sqlc.arg (ends_at)::timestamptz
  AND ends_at > sqlc.arg (starts_at)::timestamptz
ORDER BY
  match_id
LIMIT
  100;

-- name: InsertMatch :one
INSERT INTO
  event_matches (
    event_id,
    team1_id,
    team2_id,
    starts_at,
    ends_at,
    created_by,
    updated_by
  )
VALUES
  (
    sqlc.arg (event_id),
    sqlc.arg (team1_id),
    sqlc.arg (team2_id),
    sqlc.arg (starts_at),
    sqlc.arg (ends_at),
    sqlc.arg (user_id),
    sqlc.arg (user_id)
  )
RETURNING
  match_id;

-- name: UpdateMatch :exec
UPDATE event_matches
SET
  team1_id = sqlc.arg (team1_id),
  team2_id = sqlc.arg (team2_id),
  starts_at = sqlc.arg (starts_at),
  ends_at = sqlc.arg (ends_at),
  updated_by = sqlc.arg (user_id),
  updated_at = now()
WHERE
  match_id = sqlc.arg (match_id);

-- name: DeleteMatch :execrows
DELETE FROM event_matches
WHERE
  match_id = sqlc.arg (match_id)
  AND event_id = sqlc.arg (event_id);

-- name: ListEventsMatches :many
-- ListEventsMatches returns the matches of the organization's events of
-- event_ids with both teams, by event, then start, then ID (G7).
SELECT
  m.event_id,
  m.match_id,
  m.starts_at,
  m.ends_at,
  t1.team_id AS team1_id,
  t1.team_name AS team1_name,
  t2.team_id AS team2_id,
  t2.team_name AS team2_name
FROM
  event_matches m
  JOIN events e ON e.event_id = m.event_id
  JOIN teams t1 ON t1.team_id = m.team1_id
  JOIN teams t2 ON t2.team_id = m.team2_id
WHERE
  e.org_id = sqlc.arg (org_id)
  AND m.event_id = ANY (sqlc.arg (event_ids)::bigint[])
ORDER BY
  m.event_id,
  m.starts_at,
  m.match_id;

-- name: GetOrgEventMatch :one
-- GetOrgEventMatch returns one match of one of the organization's events
-- with both teams (a match change's answer).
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
  JOIN events e ON e.event_id = m.event_id
  JOIN teams t1 ON t1.team_id = m.team1_id
  JOIN teams t2 ON t2.team_id = m.team2_id
WHERE
  m.match_id = sqlc.arg (match_id)
  AND m.event_id = sqlc.arg (event_id)
  AND e.org_id = sqlc.arg (org_id);

-- name: ShiftEventMatches :execrows
-- ShiftEventMatches moves every match of the event by shift_us
-- microseconds (an event PATCH with shift_matches, under the event's FOR
-- UPDATE lock): their order, lengths and overlaps stay as they were.
UPDATE event_matches
SET
  starts_at = starts_at + sqlc.arg (shift_us)::bigint * interval '1 microsecond',
  ends_at = ends_at + sqlc.arg (shift_us)::bigint * interval '1 microsecond',
  updated_by = sqlc.arg (user_id),
  updated_at = now()
WHERE
  event_id = sqlc.arg (event_id);

-- name: EventHasMatches :one
SELECT EXISTS (SELECT 1 FROM event_matches WHERE event_id = sqlc.arg (event_id));

-- name: ListTeams :many
-- ListTeams is ListArtists for teams, optionally of one subcategory (the
-- matches picker, G6).
SELECT
  team_id,
  team_name,
  subcategory_id,
  lower(btrim(team_name))::text AS sort_key
FROM
  teams
WHERE
  (sqlc.narg (q)::text IS NULL OR team_name ILIKE '%' || sqlc.narg (q)::text || '%' ESCAPE '\')
  AND (sqlc.narg (subcategory_id)::bigint IS NULL OR subcategory_id = sqlc.narg (subcategory_id)::bigint)
  AND (
    sqlc.narg (after_key)::text IS NULL
    OR (lower(btrim(team_name)), team_id) > (sqlc.narg (after_key)::text, sqlc.arg (after_id)::bigint)
  )
ORDER BY
  lower(btrim(team_name)),
  team_id
LIMIT
  sqlc.arg (row_limit);

-- name: InsertTeam :one
-- InsertTeam adds a team (cmd/orgadmin create-team, G6). A name the
-- subcategory already has, ignoring case and outer spaces
-- (teams_subcategory_name_ci_key), fails with 23505; an unknown
-- subcategory or venue with 23503.
INSERT INTO
  teams (team_name, subcategory_id, venue_id)
VALUES
  (sqlc.arg (team_name), sqlc.arg (subcategory_id), sqlc.arg (venue_id))
RETURNING
  team_id;

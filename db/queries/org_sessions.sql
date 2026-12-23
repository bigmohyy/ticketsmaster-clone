-- Organizer sessions (step 6, build step 1): the same rules as the fan
-- sessions in auth.sql, in org_sessions, each also tied to one
-- organization the person is a member of. See auth.sql for why each query
-- is written as it is; only the differences are explained here.

-- name: CreateOrgSession :one
-- CreateOrgSession stores a new organizer session while verified_hash is
-- still the user's password hash (as CreateSession) AND the user is still a
-- member of org_id, and returns the member's role as it is now (the login's
-- answer shows it). No row means either changed, and the login answers 401.
-- FOR SHARE locks the membership row too. A member's removal or role
-- change locks that row FOR UPDATE before deleting their sessions
-- (LockMember), so either this insert waits for it and then finds no
-- membership (or the new role), or the change waits for this insert and
-- then deletes the new session with the others, marking it in the cache.
-- (The insert's foreign key check on organization_members alone would also
-- wait for that lock; FOR SHARE makes it explicit, and locks the users row
-- against a password change, as CreateSession does.)
WITH
  member AS (
    SELECT
      u.user_id,
      m.org_id,
      m.member_role
    FROM
      users u
      JOIN organization_members m ON m.user_id = u.user_id
    WHERE
      u.user_id = sqlc.arg (user_id)
      AND m.org_id = sqlc.arg (org_id)
      AND u.password_hash = sqlc.arg (verified_hash)
    FOR SHARE
  ),
  created AS (
    INSERT INTO
      org_sessions (
        token_hash,
        user_id,
        org_id,
        created_at,
        expires_at,
        absolute_expires_at
      )
    SELECT
      sqlc.arg (token_hash)::bytea,
      user_id,
      org_id,
      sqlc.arg (created_at)::timestamptz,
      sqlc.arg (expires_at)::timestamptz,
      sqlc.arg (absolute_expires_at)::timestamptz
    FROM
      member
    RETURNING
      org_id
  )
SELECT
  member.member_role
FROM
  member
  JOIN created ON created.org_id = member.org_id;

-- name: GetOrgSession :one
-- GetOrgSession finds a valid organizer session of user_id (the token's
-- user, as GetSession) with the member's current role. The role is read
-- live, but changing it also ends the member's sessions (M4), so a cached
-- session never keeps an old role.
SELECT
  s.user_id,
  s.org_id,
  m.member_role,
  s.expires_at,
  s.absolute_expires_at
FROM
  org_sessions s
  JOIN organization_members m ON m.org_id = s.org_id
  AND m.user_id = s.user_id
WHERE
  s.token_hash = sqlc.arg (token_hash)
  AND s.user_id = sqlc.arg (user_id)
  AND s.expires_at > sqlc.arg (now);

-- name: SlideOrgSession :one
UPDATE org_sessions
SET
  expires_at = least(sqlc.arg (expires_at)::timestamptz, absolute_expires_at)
WHERE
  token_hash = sqlc.arg (token_hash)
  AND expires_at > sqlc.arg (now)
RETURNING
  expires_at;

-- name: DeleteOrgSession :execrows
DELETE FROM org_sessions
WHERE
  token_hash = sqlc.arg (token_hash);

-- name: DeleteUserOrgSessions :many
-- DeleteUserOrgSessions ends every organizer session of a person, in every
-- organization: log out everywhere and the password change.
DELETE FROM org_sessions
WHERE
  user_id = sqlc.arg (user_id)
RETURNING
  token_hash;

-- name: DeleteExpiredOrgSessions :execrows
-- DeleteExpiredOrgSessions is DeleteExpiredSessions for org_sessions (the
-- same batch picked once, oldest expiry first, SKIP LOCKED).
DELETE FROM org_sessions
WHERE
  token_hash = ANY (
    ARRAY(
      SELECT
        s.token_hash
      FROM
        org_sessions s
      WHERE
        s.expires_at <= sqlc.arg (now)
      ORDER BY
        s.expires_at
      LIMIT
        sqlc.arg (batch_size)
      FOR UPDATE
        SKIP LOCKED
    )
  )
  AND expires_at <= sqlc.arg (now);

-- name: ListUserMemberships :many
-- ListUserMemberships lists a person's organizations, for the login (M3):
-- one is used, several need org_id.
SELECT
  o.org_id,
  o.org_name,
  m.member_role
FROM
  organization_members m
  JOIN organizations o ON o.org_id = m.org_id
WHERE
  m.user_id = sqlc.arg (user_id)
ORDER BY
  o.org_id;

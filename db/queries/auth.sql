-- name: CreateUser :one
-- CreateUser inserts a fan (docs/api-design.md → "Step 3 design"). The
-- email arrives already trimmed and lowercased; the schema refuses anything
-- else (users.email CHECK). An email that already has an account fails
-- with a unique violation on users_email_key, which signup turns into
-- 409 email_taken.
INSERT INTO
  users (email, password_hash, first_name, last_name)
VALUES
  (
    sqlc.arg (email),
    sqlc.arg (password_hash),
    sqlc.arg (first_name),
    sqlc.arg (last_name)
  )
RETURNING
  user_id,
  email,
  first_name,
  last_name,
  created_at;

-- name: GetUserByEmail :one
-- GetUserByEmail is for login: the account and its password hash.
SELECT
  user_id,
  email,
  password_hash,
  first_name,
  last_name,
  created_at
FROM
  users
WHERE
  email = sqlc.arg (email);

-- name: GetUser :one
-- GetUser is for GET /me. It never reads the password hash.
SELECT
  user_id,
  email,
  first_name,
  last_name,
  created_at
FROM
  users
WHERE
  user_id = sqlc.arg (user_id);

-- name: GetUserPasswordHash :one
-- GetUserPasswordHash is for PATCH /me, which checks the current password
-- before changing the email or the password.
SELECT
  password_hash
FROM
  users
WHERE
  user_id = sqlc.arg (user_id);

-- name: UpdateUserProfile :one
-- UpdateUserProfile changes the fields that are given (not NULL) and keeps
-- the others. A new email that another account has fails with a unique
-- violation on users_email_key, like signup.
UPDATE users
SET
  email = coalesce(sqlc.narg (email), email),
  first_name = coalesce(sqlc.narg (first_name), first_name),
  last_name = coalesce(sqlc.narg (last_name), last_name),
  updated_at = now()
WHERE
  user_id = sqlc.arg (user_id)
RETURNING
  user_id,
  email,
  first_name,
  last_name,
  created_at;

-- name: UpdateUserPasswordHash :execrows
-- UpdateUserPasswordHash stores a new hash: a password change, or a login
-- re-hashing a password stored with older settings.
UPDATE users
SET
  password_hash = sqlc.arg (password_hash),
  updated_at = now()
WHERE
  user_id = sqlc.arg (user_id);

-- name: CreateSession :exec
-- CreateSession stores a new session. token_hash is the SHA-256 of the
-- cookie's token, never the token itself.
--
-- Session times always come from the caller (the service's clock), like
-- the catalog's Now: tests can put a session exactly at its expiry without
-- waiting, and the expiry the Redis cache keeps (3.3) comes from the same
-- clock as the one these queries check.
INSERT INTO
  sessions (
    token_hash,
    user_id,
    created_at,
    expires_at,
    absolute_expires_at
  )
VALUES
  (
    sqlc.arg (token_hash),
    sqlc.arg (user_id),
    sqlc.arg (created_at),
    sqlc.arg (expires_at),
    sqlc.arg (absolute_expires_at)
  );

-- name: GetSession :one
-- GetSession finds a session that is still valid at now. An expired one is
-- "not found", exactly like an unknown token.
SELECT
  user_id,
  expires_at,
  absolute_expires_at
FROM
  sessions
WHERE
  token_hash = sqlc.arg (token_hash)
  AND expires_at > sqlc.arg (now);

-- name: SlideSession :one
-- SlideSession moves a valid session's expiry to expires_at (now plus the
-- idle timeout), but never past its absolute limit. No row means the
-- session has expired or was deleted in the meantime.
UPDATE sessions
SET
  expires_at = least(sqlc.arg (expires_at)::timestamptz, absolute_expires_at)
WHERE
  token_hash = sqlc.arg (token_hash)
  AND expires_at > sqlc.arg (now)
RETURNING
  expires_at;

-- name: DeleteSession :execrows
-- DeleteSession is logout on this device.
DELETE FROM sessions
WHERE
  token_hash = sqlc.arg (token_hash);

-- name: DeleteUserSessions :many
-- DeleteUserSessions is "log out everywhere". It returns the deleted
-- hashes, so the caller can delete their Redis cache entries too.
DELETE FROM sessions
WHERE
  user_id = sqlc.arg (user_id)
RETURNING
  token_hash;

-- name: DeleteOtherUserSessions :many
-- DeleteOtherUserSessions ends every session of the user except keep (the
-- one changing the password). It returns the deleted hashes, like
-- DeleteUserSessions.
DELETE FROM sessions
WHERE
  user_id = sqlc.arg (user_id)
  AND token_hash <> sqlc.arg (keep)
RETURNING
  token_hash;

-- name: DeleteExpiredSessions :execrows
-- DeleteExpiredSessions deletes up to batch_size sessions expired at now,
-- for the hourly cleanup job, which calls it until it returns fewer than
-- batch_size: short transactions instead of one long one. Their Redis
-- entries need no cleanup: they expire with the session (3.3).
DELETE FROM sessions
WHERE
  token_hash IN (
    SELECT
      s.token_hash
    FROM
      sessions s
    WHERE
      s.expires_at <= sqlc.arg (now)
    LIMIT
      sqlc.arg (batch_size)
  );

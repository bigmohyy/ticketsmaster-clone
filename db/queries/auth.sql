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
-- before changing the password.
SELECT
  password_hash
FROM
  users
WHERE
  user_id = sqlc.arg (user_id);

-- name: UpdateUserProfile :one
-- UpdateUserProfile changes the names that are given (not NULL) and keeps
-- the others. It never changes the email: changing it waits for email
-- verification (decided 2026-11-28), so the query has no email parameter
-- to misuse until then.
UPDATE users
SET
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
-- UpdateUserPasswordHash stores a hash unconditionally. The API doesn't
-- use it: a password change uses ChangeUserPassword (only over the hash it
-- checked), a login's re-hash RehashUserPassword. Tests use it to change a
-- password behind the service's back (docs/open-items.md: keep or remove).
UPDATE users
SET
  password_hash = sqlc.arg (password_hash),
  updated_at = now()
WHERE
  user_id = sqlc.arg (user_id);

-- name: ChangeUserPassword :execrows
-- ChangeUserPassword stores the hash of a new password (PATCH /me), only
-- while old_hash, the one the current password was just checked against,
-- is still the stored one. If another password change landed in between,
-- 0 rows change, and the caller must not go on: it would overwrite that
-- change with a password checked against a hash that is gone.
--
-- The password change must run, in ONE transaction at READ COMMITTED
-- (what database.WithTx uses): first this update, then DeleteUserSessions,
-- then the new session's CreateSession. Only then can no login with the old
-- password keep a session (see CreateSession): the update's row lock makes
-- a racing CreateSession wait and find the new hash, and the delete,
-- running after it, sees any session committed before. Deleting first, or
-- REPEATABLE READ (whose delete would use a snapshot from before such a
-- session), lets one survive. Its row lock is taken first, so the new
-- session's FOR SHARE read in the same transaction can't deadlock with it.
-- TestPasswordChangeOrderStopsARacingLogin checks the service keeps this
-- order.
UPDATE users
SET
  password_hash = sqlc.arg (new_hash),
  updated_at = now()
WHERE
  user_id = sqlc.arg (user_id)
  AND password_hash = sqlc.arg (old_hash);

-- name: RehashUserPassword :execrows
-- RehashUserPassword replaces old_hash, which a login has just verified,
-- with a hash of the same password made with the current settings. It only
-- applies while old_hash is still the stored one: if the password changed
-- after the login checked it, 0 rows change, and the login must not write,
-- or it would put the old password back.
--
-- A login runs it on its own, BEFORE CreateSession, never in a transaction
-- with it: CreateSession holds a FOR SHARE lock on the user's row until its
-- transaction ends, so two logins of the same user that each did
-- CreateSession and then this update would wait for each other forever (a
-- deadlock). Then CreateSession gets the hash that is stored now: new_hash
-- if a row changed, else old_hash (see CreateSession for what 0 rows means).
UPDATE users
SET
  password_hash = sqlc.arg (new_hash),
  updated_at = now()
WHERE
  user_id = sqlc.arg (user_id)
  AND password_hash = sqlc.arg (old_hash);

-- name: CreateSession :execrows
-- CreateSession stores a new session. token_hash is the SHA-256 of the
-- cookie's token, never the token itself.
--
-- It only does so while verified_hash, the password hash the login just
-- checked (or signup just stored), is still the user's. 0 rows means the
-- stored hash changed in between, and the login answers 401. Normally that
-- is a password change; rarely another login of the same user re-hashed
-- the same password, and the 401 is false (an accepted trade-off, see
-- "Login order" in docs/api-design.md 3.5). Without
-- this check, someone who knows the old password could log in during a
-- password change and keep a session that the change was meant to end
-- (decided 2026-11-22).
--
-- FOR SHARE makes that check wait for a password change that is still in
-- progress. A plain read would see the old, committed hash, insert, and
-- commit after the change's "end the other sessions" had already run. With
-- the lock, either the change waits for this insert and then deletes the
-- new session, or this insert waits for the change and finds the new hash.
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
SELECT
  sqlc.arg (token_hash)::bytea,
  u.user_id,
  sqlc.arg (created_at)::timestamptz,
  sqlc.arg (expires_at)::timestamptz,
  sqlc.arg (absolute_expires_at)::timestamptz
FROM
  users u
WHERE
  u.user_id = sqlc.arg (user_id)
  AND u.password_hash = sqlc.arg (verified_hash)
FOR SHARE;

-- name: GetSession :one
-- GetSession finds a session that is still valid at now and belongs to
-- user_id, the user the session token names (signed: docs/api-design.md 3.4
-- D1). An expired one, or one whose user differs from the token's, is "not
-- found", exactly like an unknown token: the token and the row disagreeing
-- can only be a bug or a leaked secret, and nothing wrong may reach the
-- cache. The primary key on token_hash still finds the row.
SELECT
  user_id,
  expires_at,
  absolute_expires_at
FROM
  sessions
WHERE
  token_hash = sqlc.arg (token_hash)
  AND user_id = sqlc.arg (user_id)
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
-- DeleteOtherUserSessions ends every session of the user except keep. It
-- returns the deleted hashes, like DeleteUserSessions. The API doesn't use
-- it since the password change ends every session (decided 2026-11-28);
-- kept for a later "log out my other devices" (docs/open-items.md: keep or
-- remove).
--
-- IS DISTINCT FROM, not <>: with a nil keep (a bug in the caller), <> would
-- compare with NULL, match nothing, and silently end no session at all.
-- This way a nil keep ends every session, the safe direction.
DELETE FROM sessions
WHERE
  user_id = sqlc.arg (user_id)
  AND token_hash IS DISTINCT FROM sqlc.arg (keep)
RETURNING
  token_hash;

-- name: DeleteExpiredSessions :execrows
-- DeleteExpiredSessions deletes up to batch_size sessions expired at now,
-- for the cleanup job, which calls it until it deletes none: short
-- statements instead of one long transaction. Their Redis entries need no
-- cleanup: they expire with the session (3.3).
--
-- ORDER BY expires_at makes Postgres walk sessions_expires_at_idx from the
-- oldest expiry and stop after batch_size rows (found in review,
-- 2026-11-30). Without an order, picking a batch wasn't bounded by its
-- size: the review measured 1M rows, 31 ms for the first batch and 100 ms
-- by the fifth (before the fix); docs/api-design.md build step 8 has the
-- measurements before and after.
--
-- A huge backlog gets slower batch by batch while a long transaction is
-- open anywhere in the database: deleted rows stay in the index until
-- vacuum removes them, vacuum can't while that transaction is open, and
-- each batch walks past the earlier batches' leftovers (the review measured
-- 600k expired rows: 23 ms for the first batch, about 1.1 s by the 500th,
-- 520 s in all). Accepted and documented (2026-12-01): a backlog that size
-- needs a long outage of the worker, and the run's deadline bounds it.
--
-- SKIP LOCKED skips rows another transaction is changing (a session
-- SlideSession is extending right now): they wait for the next batch or
-- run, and two overlapping cleanup runs take different rows instead of
-- waiting for each other. The rows the subquery returns are locked by
-- this statement, so the DELETE never waits for them; FOR UPDATE also
-- re-checks the subquery's expiry test on a row committed meanwhile. The
-- same test on the DELETE itself is a safeguard: a session extended
-- before the lock is never deleted, whatever the plan.
--
-- The batch is picked once, as an array (= ANY (ARRAY (...)): an InitPlan,
-- run exactly once). With IN (SELECT ...), the planner may choose a nested
-- loop that runs the subquery again, and with SKIP LOCKED each run can pick
-- other rows, so a batch could exceed batch_size (a flaky test, found in
-- review 2026-11-25).
DELETE FROM sessions
WHERE
  token_hash = ANY (
    ARRAY(
      SELECT
        s.token_hash
      FROM
        sessions s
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

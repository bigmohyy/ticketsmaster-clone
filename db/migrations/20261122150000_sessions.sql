-- +goose Up
-- Fan sessions (step 3, docs/api-design.md → "Step 3 design" 3.2). Login
-- creates a row; the cookie holds a random token, and only its SHA-256 hash
-- is stored here, so a leaked copy of this table can't be used to log in.
--
-- expires_at is always the earlier of the idle limit and the absolute limit,
-- so "is this session valid" is one comparison: expires_at > now. Activity
-- moves expires_at forward (sliding), never past absolute_expires_at, which
-- never moves.
CREATE TABLE
  sessions (
    token_hash bytea PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (user_id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    absolute_expires_at timestamptz NOT NULL,
    CONSTRAINT sessions_token_hash_is_sha256 CHECK (length(token_hash) = 32),
    CONSTRAINT sessions_expires_after_creation CHECK (created_at < expires_at),
    CONSTRAINT sessions_expires_within_limit CHECK (expires_at <= absolute_expires_at)
  );

-- Log out everywhere, and a password change ending the other sessions.
CREATE INDEX sessions_user_id_idx ON sessions (user_id);

-- The hourly cleanup job deletes expired sessions.
CREATE INDEX sessions_expires_at_idx ON sessions (expires_at);

-- +goose Down
DROP TABLE sessions;

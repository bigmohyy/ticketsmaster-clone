-- Organizer members and sessions (step 6, build step 1; docs/api-design.md
-- "Step 6 design" 6.1: D1 B, M1-M5, D2 A).
--
-- An organization no longer logs in itself: its staff are normal users
-- (users), linked to it with a role in organization_members. One person can
-- belong to several organizations, with a role in each (M1). An organizer
-- session belongs to one person AND one organization (M3); it has its own
-- table and cookie (D2 A), so a fan session can never pass for one.
--
-- created_by / updated_by record which member made or last changed a row
-- (M5). They are nullable: rows made by the seed, and rows from before this
-- migration, have no author.

-- +goose Up
ALTER TABLE organizations
  DROP COLUMN org_email,
  DROP COLUMN password_hash;

CREATE TABLE
  organization_members (
    org_id bigint NOT NULL REFERENCES organizations (org_id) ON DELETE CASCADE,
    user_id bigint NOT NULL REFERENCES users (user_id) ON DELETE RESTRICT,
    member_role text NOT NULL CHECK (member_role IN ('owner', 'manager', 'viewer')),
    created_at timestamptz NOT NULL DEFAULT now (),
    updated_at timestamptz NOT NULL DEFAULT now (),
    PRIMARY KEY (org_id, user_id)
  );

-- A person's organizations, for the login (M3) and the password change.
CREATE INDEX organization_members_user_id_idx ON organization_members (user_id);

-- Organizer sessions, like sessions (20261122150000_sessions.sql), plus the
-- organization. The composite foreign key ties each session to a
-- membership: removing a member deletes their sessions for that
-- organization even if the code forgot to (the code deletes them itself
-- first, to clear their cache entries).
CREATE TABLE
  org_sessions (
    token_hash bytea PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (user_id) ON DELETE CASCADE,
    org_id bigint NOT NULL,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    absolute_expires_at timestamptz NOT NULL,
    FOREIGN KEY (org_id, user_id) REFERENCES organization_members (org_id, user_id) ON DELETE CASCADE,
    CONSTRAINT org_sessions_token_hash_is_sha256 CHECK (length(token_hash) = 32),
    CONSTRAINT org_sessions_expires_after_creation CHECK (created_at < expires_at),
    CONSTRAINT org_sessions_expires_within_limit CHECK (expires_at <= absolute_expires_at)
  );

-- Log out everywhere and the password change (by user), a membership's end
-- (by organization and user), and the cleanup job (by expiry).
CREATE INDEX org_sessions_user_id_idx ON org_sessions (user_id);
CREATE INDEX org_sessions_org_user_idx ON org_sessions (org_id, user_id);
CREATE INDEX org_sessions_expires_at_idx ON org_sessions (expires_at);

ALTER TABLE venues
  ADD COLUMN created_by bigint REFERENCES users (user_id),
  ADD COLUMN updated_by bigint REFERENCES users (user_id);
ALTER TABLE layouts
  ADD COLUMN created_by bigint REFERENCES users (user_id),
  ADD COLUMN updated_by bigint REFERENCES users (user_id);
ALTER TABLE events
  ADD COLUMN created_by bigint REFERENCES users (user_id),
  ADD COLUMN updated_by bigint REFERENCES users (user_id);
ALTER TABLE releases
  ADD COLUMN created_by bigint REFERENCES users (user_id),
  ADD COLUMN updated_by bigint REFERENCES users (user_id);
ALTER TABLE release_windows
  ADD COLUMN created_by bigint REFERENCES users (user_id),
  ADD COLUMN updated_by bigint REFERENCES users (user_id);
ALTER TABLE event_matches
  ADD COLUMN created_by bigint REFERENCES users (user_id),
  ADD COLUMN updated_by bigint REFERENCES users (user_id);

-- +goose Down
ALTER TABLE event_matches DROP COLUMN updated_by, DROP COLUMN created_by;
ALTER TABLE release_windows DROP COLUMN updated_by, DROP COLUMN created_by;
ALTER TABLE releases DROP COLUMN updated_by, DROP COLUMN created_by;
ALTER TABLE events DROP COLUMN updated_by, DROP COLUMN created_by;
ALTER TABLE layouts DROP COLUMN updated_by, DROP COLUMN created_by;
ALTER TABLE venues DROP COLUMN updated_by, DROP COLUMN created_by;

DROP TABLE org_sessions;
DROP TABLE organization_members;

-- The organization logins can't come back: their emails and password
-- hashes are gone. Each organization gets a placeholder email (unique, as
-- the column requires) and a hash no password matches, so the NOT NULL
-- columns can return.
ALTER TABLE organizations
  ADD COLUMN org_email text,
  ADD COLUMN password_hash text;
UPDATE organizations
SET
  org_email = 'org-' || org_id || '@restored.invalid',
  password_hash = 'restored-placeholder-not-a-valid-hash';
ALTER TABLE organizations
  ALTER COLUMN org_email SET NOT NULL,
  ALTER COLUMN password_hash SET NOT NULL,
  ADD CONSTRAINT organizations_org_email_key UNIQUE (org_email),
  ADD CONSTRAINT organizations_org_email_check CHECK (org_email = lower(org_email));

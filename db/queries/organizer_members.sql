-- Organizer members (step 6, build step 1; docs/api-design.md "Step 6
-- design" M1-M4). Every write first locks the organization's row
-- (LockOrganization), so two owners changing members at once run one after
-- the other: the "at least one owner" check can't be beaten by two
-- demotions that each still see the other owner.

-- name: GetOrganization :one
SELECT
  org_id,
  org_name
FROM
  organizations
WHERE
  org_id = sqlc.arg (org_id);

-- name: LockOrganization :one
SELECT
  org_id
FROM
  organizations
WHERE
  org_id = sqlc.arg (org_id)
FOR UPDATE;

-- name: ListMembers :many
SELECT
  m.user_id,
  u.email,
  u.first_name,
  u.last_name,
  m.member_role,
  m.created_at
FROM
  organization_members m
  JOIN users u ON u.user_id = m.user_id
WHERE
  m.org_id = sqlc.arg (org_id)
ORDER BY
  m.created_at,
  m.user_id;

-- name: GetMember :one
SELECT
  m.user_id,
  u.email,
  u.first_name,
  u.last_name,
  m.member_role,
  m.created_at
FROM
  organization_members m
  JOIN users u ON u.user_id = m.user_id
WHERE
  m.org_id = sqlc.arg (org_id)
  AND m.user_id = sqlc.arg (user_id);

-- name: LockMember :one
-- LockMember is GetMember holding the membership row's lock until the
-- change commits: a removal or role change takes it before deleting the
-- member's sessions, so a login creating a session for this membership
-- (CreateOrgSession, FOR SHARE) either waits for the change or finishes
-- before it, and its session is then among those the change deletes.
SELECT
  m.user_id,
  u.email,
  u.first_name,
  u.last_name,
  m.member_role,
  m.created_at
FROM
  organization_members m
  JOIN users u ON u.user_id = m.user_id
WHERE
  m.org_id = sqlc.arg (org_id)
  AND m.user_id = sqlc.arg (user_id)
FOR UPDATE OF m;

-- name: GetUserIDByEmail :one
SELECT
  user_id
FROM
  users
WHERE
  email = sqlc.arg (email);

-- name: AddMember :execrows
-- AddMember adds an existing user with a role. 0 rows: already a member.
INSERT INTO
  organization_members (org_id, user_id, member_role)
VALUES
  (
    sqlc.arg (org_id),
    sqlc.arg (user_id),
    sqlc.arg (member_role)
  )
ON CONFLICT (org_id, user_id) DO NOTHING;

-- name: UpdateMemberRole :execrows
UPDATE organization_members
SET
  member_role = sqlc.arg (member_role),
  updated_at = now()
WHERE
  org_id = sqlc.arg (org_id)
  AND user_id = sqlc.arg (user_id);

-- name: DeleteMember :execrows
DELETE FROM organization_members
WHERE
  org_id = sqlc.arg (org_id)
  AND user_id = sqlc.arg (user_id);

-- name: CountOwners :one
SELECT
  count(*)::int AS owners
FROM
  organization_members
WHERE
  org_id = sqlc.arg (org_id)
  AND member_role = 'owner';

-- name: CreateOrganization :one
-- CreateOrganization is for cmd/orgadmin (D3), with its first owner added
-- in the same transaction (AddMember).
INSERT INTO
  organizations (org_name)
VALUES
  (sqlc.arg (org_name))
RETURNING
  org_id;

-- name: DeleteMemberOrgSessions :many
-- DeleteMemberOrgSessions ends a person's organizer sessions for one
-- organization, in the transaction of the change that ends them (their role
-- changed, or they were removed: M4), and returns their hashes for the
-- cache's markers. It lives with the member queries because packages follow
-- transactions: auth owns the sessions' rules, but this delete is part of
-- the organizer package's member change.
DELETE FROM org_sessions
WHERE
  org_id = sqlc.arg (org_id)
  AND user_id = sqlc.arg (user_id)
RETURNING
  token_hash;

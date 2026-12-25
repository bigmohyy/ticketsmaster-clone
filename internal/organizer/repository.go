package organizer

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// Conn is what a Repository runs on: the pool, or a transaction.
type Conn interface {
	db.DBTX
	database.Beginner
}

// Repository is the organizer side's data access: thin, over sqlc.
type Repository struct {
	q    *db.Queries
	conn Conn
}

// NewRepository returns a repository using conn, a pool or a transaction.
func NewRepository(conn Conn) *Repository {
	return &Repository{q: db.New(conn), conn: conn}
}

// inTx runs fn with a repository inside one transaction.
func (r *Repository) inTx(ctx context.Context, fn func(tx *Repository) error) error {
	return database.WithTx(ctx, r.conn, func(tx pgx.Tx) error {
		return fn(NewRepository(tx))
	})
}

// inSnapshot runs fn's reads in one read-only REPEATABLE READ snapshot
// (database.WithSnapshot; on a transaction, a savepoint of it), so reads
// that belong together, like an event with its artists and matches, see
// the same moment.
func (r *Repository) inSnapshot(ctx context.Context, fn func(tx *Repository) error) error {
	return database.WithSnapshot(ctx, r.conn, func(tx pgx.Tx) error {
		return fn(NewRepository(tx))
	})
}

// errNoRow is a lookup that found nothing; the service turns it into its
// own answer.
var errNoRow = errors.New("organizer: not found")

func (r *Repository) listMembers(ctx context.Context, orgID int64) ([]Member, error) {
	rows, err := r.q.ListMembers(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	out := make([]Member, len(rows))
	for i, row := range rows {
		out[i] = Member{UserID: row.UserID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName,
			Role: row.MemberRole, CreatedAt: row.CreatedAt.UTC()}
	}
	return out, nil
}

func (r *Repository) member(ctx context.Context, orgID, userID int64) (Member, error) {
	row, err := r.q.GetMember(ctx, db.GetMemberParams{OrgID: orgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Member{}, errNoRow
	}
	if err != nil {
		return Member{}, fmt.Errorf("get member: %w", err)
	}
	return Member{UserID: row.UserID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName,
		Role: row.MemberRole, CreatedAt: row.CreatedAt.UTC()}, nil
}

// lockMember is member, holding the membership row's lock until the
// transaction ends (LockMember): a login creating a session for it waits.
func (r *Repository) lockMember(ctx context.Context, orgID, userID int64) (Member, error) {
	row, err := r.q.LockMember(ctx, db.LockMemberParams{OrgID: orgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Member{}, errNoRow
	}
	if err != nil {
		return Member{}, fmt.Errorf("lock member: %w", err)
	}
	return Member{UserID: row.UserID, Email: row.Email, FirstName: row.FirstName, LastName: row.LastName,
		Role: row.MemberRole, CreatedAt: row.CreatedAt.UTC()}, nil
}

// lockOrganization takes the organization's row lock: member changes of
// one organization run one at a time. No such organization is errNoRow.
func (r *Repository) lockOrganization(ctx context.Context, orgID int64) error {
	_, err := r.q.LockOrganization(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNoRow
	}
	if err != nil {
		return fmt.Errorf("lock organization: %w", err)
	}
	return nil
}

func (r *Repository) userIDByEmail(ctx context.Context, email string) (int64, error) {
	id, err := r.q.GetUserIDByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errNoRow
	}
	if err != nil {
		return 0, fmt.Errorf("find user: %w", err)
	}
	return id, nil
}

// addMember reports false if the person is already a member.
func (r *Repository) addMember(ctx context.Context, orgID, userID int64, role string) (bool, error) {
	n, err := r.q.AddMember(ctx, db.AddMemberParams{OrgID: orgID, UserID: userID, MemberRole: role})
	if err != nil {
		return false, fmt.Errorf("add member: %w", err)
	}
	return n == 1, nil
}

func (r *Repository) setRole(ctx context.Context, orgID, userID int64, role string) error {
	if _, err := r.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{OrgID: orgID, UserID: userID, MemberRole: role}); err != nil {
		return fmt.Errorf("update member role: %w", err)
	}
	return nil
}

func (r *Repository) deleteMember(ctx context.Context, orgID, userID int64) error {
	if _, err := r.q.DeleteMember(ctx, db.DeleteMemberParams{OrgID: orgID, UserID: userID}); err != nil {
		return fmt.Errorf("delete member: %w", err)
	}
	return nil
}

func (r *Repository) countOwners(ctx context.Context, orgID int64) (int, error) {
	n, err := r.q.CountOwners(ctx, orgID)
	if err != nil {
		return 0, fmt.Errorf("count owners: %w", err)
	}
	return int(n), nil
}

// endMemberSessions deletes a member's organizer sessions for orgID and
// returns their hashes, for the organizer Sessions' MarkDeleted after the
// transaction.
func (r *Repository) endMemberSessions(ctx context.Context, orgID, userID int64) ([][]byte, error) {
	hashes, err := r.q.DeleteMemberOrgSessions(ctx, db.DeleteMemberOrgSessionsParams{OrgID: orgID, UserID: userID})
	if err != nil {
		return nil, fmt.Errorf("delete member organizer sessions: %w", err)
	}
	return hashes, nil
}

// errNameTaken: another organization has this name (org_name is unique).
var errNameTaken = errors.New("organizer: organization name taken")

// createOrganization makes an organization and its first owner (cmd/orgadmin).
func (r *Repository) createOrganization(ctx context.Context, name string, ownerID int64) (int64, error) {
	orgID, err := r.q.CreateOrganization(ctx, name)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "organizations_org_name_key" {
		return 0, errNameTaken
	}
	if err != nil {
		return 0, fmt.Errorf("create organization: %w", err)
	}
	if _, err := r.addMember(ctx, orgID, ownerID, auth.RoleOwner); err != nil {
		return 0, err
	}
	return orgID, nil
}

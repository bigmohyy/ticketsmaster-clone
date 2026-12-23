package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bigmohyy/ticketsmaster-clone/internal/db"
)

// The Repository's organizer-session methods (step 6, D2 A): the
// org_sessions table, beside the fan sessions (session.go) in the one
// repository of the package. The fan methods already implement
// sessionStore under its method names, so the organizer ones get their own
// names, and orgSessionStore adapts them to sessionStore for
// NewOrgSessions, which puts the same read cap and Redis cache in front.

// errNeedsOrganization is the organizer store's create: an organizer
// session is always made by CreateForOrg, which knows the organization.
var errNeedsOrganization = errors.New("auth: an organizer session needs an organization")

// errNoOrganization: no organization has that ID.
var errNoOrganization = errors.New("auth: no such organization")

// orgSessionStore is the Repository seen as the organizer sessions'
// sessionStore.
type orgSessionStore struct {
	r *Repository
}

func (o orgSessionStore) create(context.Context, []byte, int64, string, time.Time, time.Time, time.Time) (bool, error) {
	return false, errNeedsOrganization // a bug: Sessions.CreateForOrg never calls it
}

func (o orgSessionStore) get(ctx context.Context, tokenHash []byte, userID int64, now time.Time) (Session, error) {
	return o.r.getOrgSession(ctx, tokenHash, userID, now)
}

func (o orgSessionStore) slide(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) (time.Time, error) {
	return o.r.slideOrgSession(ctx, tokenHash, expiresAt, now)
}

func (o orgSessionStore) delete(ctx context.Context, tokenHash []byte) (bool, error) {
	return o.r.deleteOrgSession(ctx, tokenHash)
}

// createOrgSession stores the session while verifiedHash is still the
// user's password hash and the user is still a member of orgID
// (CreateOrgSession), and returns their role as it is now; created is
// false if either changed.
func (r *Repository) createOrgSession(ctx context.Context, tokenHash []byte, userID, orgID int64, verifiedHash string,
	createdAt, expiresAt, absoluteExpiresAt time.Time) (role string, created bool, err error) {
	role, err = r.q.CreateOrgSession(ctx, db.CreateOrgSessionParams{
		TokenHash: tokenHash, UserID: userID, OrgID: orgID, VerifiedHash: verifiedHash,
		CreatedAt: createdAt, ExpiresAt: expiresAt, AbsoluteExpiresAt: absoluteExpiresAt,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("create organizer session: %w", err)
	}
	return role, true, nil
}

// getOrgSession finds the session only if it belongs to userID (as get),
// with the member's role read now.
func (r *Repository) getOrgSession(ctx context.Context, tokenHash []byte, userID int64, now time.Time) (Session, error) {
	row, err := r.q.GetOrgSession(ctx, db.GetOrgSessionParams{TokenHash: tokenHash, UserID: userID, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, fmt.Errorf("get organizer session: %w", err)
	}
	return Session{UserID: row.UserID, OrgID: row.OrgID, Role: row.MemberRole,
		ExpiresAt: row.ExpiresAt.UTC(), AbsoluteExpiresAt: row.AbsoluteExpiresAt.UTC()}, nil
}

func (r *Repository) slideOrgSession(ctx context.Context, tokenHash []byte, expiresAt, now time.Time) (time.Time, error) {
	got, err := r.q.SlideOrgSession(ctx, db.SlideOrgSessionParams{TokenHash: tokenHash, ExpiresAt: expiresAt, Now: now})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrNoSession
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("slide organizer session: %w", err)
	}
	return got.UTC(), nil
}

func (r *Repository) deleteOrgSession(ctx context.Context, tokenHash []byte) (bool, error) {
	n, err := r.q.DeleteOrgSession(ctx, tokenHash)
	if err != nil {
		return false, fmt.Errorf("delete organizer session: %w", err)
	}
	return n == 1, nil
}

// deleteUserOrgSessions ends every organizer session of a person, in every
// organization, and returns their hashes.
func (r *Repository) deleteUserOrgSessions(ctx context.Context, userID int64) ([][]byte, error) {
	hashes, err := r.q.DeleteUserOrgSessions(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("delete user organizer sessions: %w", err)
	}
	return hashes, nil
}

// Membership is one organization a person belongs to, and their role in it.
type Membership struct {
	OrgID   int64
	OrgName string
	Role    string
}

// memberships lists a person's organizations, oldest first (the login's
// choice, M3).
func (r *Repository) memberships(ctx context.Context, userID int64) ([]Membership, error) {
	rows, err := r.q.ListUserMemberships(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list memberships: %w", err)
	}
	out := make([]Membership, len(rows))
	for i, row := range rows {
		out[i] = Membership{OrgID: row.OrgID, OrgName: row.OrgName, Role: row.MemberRole}
	}
	return out, nil
}

// organizationName returns orgID's name, or errNoOrganization.
func (r *Repository) organizationName(ctx context.Context, orgID int64) (string, error) {
	org, err := r.q.GetOrganization(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNoOrganization
	}
	if err != nil {
		return "", fmt.Errorf("get organization: %w", err)
	}
	return org.OrgName, nil
}

// deleteExpiredOrgSessions is DeleteExpiredOrgSessions, for the cleanup
// job.
func (r *Repository) deleteExpiredOrgSessions(ctx context.Context, now time.Time, batchSize int32) (int64, error) {
	n, err := r.q.DeleteExpiredOrgSessions(ctx, db.DeleteExpiredOrgSessionsParams{Now: now, BatchSize: batchSize})
	if err != nil {
		return 0, fmt.Errorf("delete expired organizer sessions: %w", err)
	}
	return n, nil
}

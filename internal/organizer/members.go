// Package organizer is the organizer side (step 6, docs/api-design.md
// "Step 6 design"): members first (build step 1), then venues, layouts,
// events, releases, windows and matches. The organizer's identity always
// comes from the session (auth.OrganizerFrom), never from the URL, and
// every ID a request names, in the URL or the body, must belong to the
// signed-in organization: otherwise 404 (6.0).
package organizer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The members endpoints' answers.
var (
	errMemberNotFound = apperr.NotFound("member_not_found", "That person isn't a member of this organization.")
	errUserNotFound   = apperr.NotFound("user_not_found", "No account has that email. They need to sign up first.")
	errMemberExists   = apperr.Conflict("member_exists", "That person is already a member of this organization.")
	errLastOwner      = apperr.Conflict("last_owner",
		"An organization needs at least one owner: make someone else an owner first.")
	errOrganizationNotFound = apperr.NotFound("organization_not_found", "No organization has that ID.")
)

// checkRole refuses a role the code doesn't know, in the service too: the
// handlers' Validate checks it, but another caller (cmd/orgadmin, a test)
// must not store one either (the database's CHECK would answer a 500).
func checkRole(role string) error {
	if !auth.ValidRole(role) {
		return apperr.InvalidFields(map[string]string{"role": "must be owner, manager or viewer"})
	}
	return nil
}

// Member is a person in an organization, as the API shows them.
type Member struct {
	UserID    int64     `json:"user_id"`
	Email     string    `json:"email"`
	FirstName string    `json:"first_name"`
	LastName  string    `json:"last_name"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

// SessionMarker marks ended organizer sessions in the cache after a
// transaction deleted them (*auth.Sessions, the organizer ones).
type SessionMarker interface {
	MarkDeleted(ctx context.Context, hashes [][]byte)
}

// Members is the members' rules (M2, M4): listing them, and an owner
// adding, re-roling and removing them.
type Members struct {
	repo     *Repository
	sessions SessionMarker
	hooks    testHooks // its functions are unset in production
}

// testHooks are points where a test can make another session do something
// at an exact moment (as checkout's). Its functions are unset in
// production, and set only from test code (export_test.go).
type testHooks struct {
	// afterLock runs inside Remove's transaction once the member's row is
	// locked: a login can be started at that moment.
	afterLock func()
}

// NewMembers returns the members service. sessions marks the organizer
// sessions a change ends (required).
func NewMembers(repo *Repository, sessions SessionMarker) *Members {
	return &Members{repo: repo, sessions: sessions}
}

// List returns the organization's members, oldest first.
func (m *Members) List(ctx context.Context, orgID int64) ([]Member, error) {
	return m.repo.listMembers(ctx, orgID)
}

// Add makes an existing account (by email) a member with role (M4 A: no
// invitation until emails exist). An email without an account is 404
// user_not_found: the owner learns whether an email has an account, which
// signup's 409 email_taken already tells anyone.
func (m *Members) Add(ctx context.Context, orgID int64, email, role string) (Member, error) {
	if err := checkRole(role); err != nil {
		return Member{}, err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	var out Member
	err := m.repo.inTx(ctx, func(tx *Repository) error {
		if err := lockOrganization(ctx, tx, orgID); err != nil {
			return err
		}
		userID, err := tx.userIDByEmail(ctx, email)
		if errors.Is(err, errNoRow) {
			return errUserNotFound
		}
		if err != nil {
			return err
		}
		added, err := tx.addMember(ctx, orgID, userID, role)
		if err != nil {
			return err
		}
		if !added {
			return errMemberExists
		}
		out, err = tx.member(ctx, orgID, userID)
		return err
	})
	return out, err
}

// ChangeRole sets a member's role. The organization keeps at least one
// owner (409 last_owner). The member's organizer sessions for this
// organization end in the same transaction (M4), so the new role applies
// from their next login. Setting the role they already have changes
// nothing and ends nothing.
func (m *Members) ChangeRole(ctx context.Context, orgID, userID int64, role string) (Member, error) {
	if err := checkRole(role); err != nil {
		return Member{}, err
	}
	var out Member
	var ended [][]byte
	err := m.repo.inTx(ctx, func(tx *Repository) error {
		current, err := lockAndGet(ctx, tx, orgID, userID)
		if err != nil {
			return err
		}
		if current.Role == role {
			out = current
			return nil
		}
		if current.Role == auth.RoleOwner {
			if err := ensureAnotherOwner(ctx, tx, orgID); err != nil {
				return err
			}
		}
		if err := tx.setRole(ctx, orgID, userID, role); err != nil {
			return err
		}
		if ended, err = tx.endMemberSessions(ctx, orgID, userID); err != nil {
			return err
		}
		out, err = tx.member(ctx, orgID, userID)
		return err
	})
	m.markEnded(ctx, ended)
	return out, err
}

// Remove takes a member out of the organization, ending their organizer
// sessions for it in the same transaction. The last owner can't be
// removed (409 last_owner). The member's row is locked first (lockAndGet),
// so a login creating a session for this membership at the same moment
// either finishes before the delete below, whose list (and cache markers)
// then includes its session, or waits and finds no membership: no session
// of a removed member survives in the cache.
func (m *Members) Remove(ctx context.Context, orgID, userID int64) error {
	var ended [][]byte
	err := m.repo.inTx(ctx, func(tx *Repository) error {
		current, err := lockAndGet(ctx, tx, orgID, userID)
		if err != nil {
			return err
		}
		if m.hooks.afterLock != nil {
			m.hooks.afterLock()
		}
		if current.Role == auth.RoleOwner {
			if err := ensureAnotherOwner(ctx, tx, orgID); err != nil {
				return err
			}
		}
		// Deleted first, to have their hashes for the cache; the foreign
		// key's cascade would delete them with the membership anyway.
		if ended, err = tx.endMemberSessions(ctx, orgID, userID); err != nil {
			return err
		}
		return tx.deleteMember(ctx, orgID, userID)
	})
	m.markEnded(ctx, ended)
	return err
}

// markEnded marks the sessions a change deleted, whatever the transaction's
// outcome (as the password change does, auth/me.go): after a rollback they
// look logged out for up to the markers' 5 minutes, which is accepted.
func (m *Members) markEnded(ctx context.Context, hashes [][]byte) {
	if len(hashes) > 0 {
		m.sessions.MarkDeleted(context.WithoutCancel(ctx), hashes)
		slog.InfoContext(ctx, "organizer sessions ended by a membership change", "sessions", len(hashes))
	}
}

// lockOrganization takes the organization's row lock (member changes of
// one organization run one at a time), or answers 404
// organization_not_found.
func lockOrganization(ctx context.Context, tx *Repository, orgID int64) error {
	err := tx.lockOrganization(ctx, orgID)
	if errors.Is(err, errNoRow) {
		return errOrganizationNotFound
	}
	return err
}

// lockAndGet locks the organization, then the member's row (see Remove),
// and returns the member, or 404 member_not_found.
func lockAndGet(ctx context.Context, tx *Repository, orgID, userID int64) (Member, error) {
	if err := lockOrganization(ctx, tx, orgID); err != nil {
		return Member{}, err
	}
	m, err := tx.lockMember(ctx, orgID, userID)
	if errors.Is(err, errNoRow) {
		return Member{}, errMemberNotFound
	}
	return m, err
}

// ensureAnotherOwner refuses a change that would leave no owner: the
// member being changed is an owner, so another must exist. The
// organization's row lock keeps the count true until the commit, so two
// owners demoting each other at once can't both pass.
func ensureAnotherOwner(ctx context.Context, tx *Repository, orgID int64) error {
	owners, err := tx.countOwners(ctx, orgID)
	if err != nil {
		return err
	}
	if owners < 2 {
		return errLastOwner
	}
	return nil
}

// CreateOrganization makes an organization with its first owner, the
// account with ownerEmail (cmd/orgadmin, D3). It returns the new org_id.
func CreateOrganization(ctx context.Context, repo *Repository, name, ownerEmail string) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, errors.New("the organization needs a name")
	}
	var orgID int64
	err := repo.inTx(ctx, func(tx *Repository) error {
		ownerID, err := tx.userIDByEmail(ctx, strings.ToLower(strings.TrimSpace(ownerEmail)))
		if errors.Is(err, errNoRow) {
			return fmt.Errorf("no account has the email %q: sign up first", ownerEmail)
		}
		if err != nil {
			return err
		}
		orgID, err = tx.createOrganization(ctx, name, ownerID)
		if errors.Is(err, errNameTaken) {
			return fmt.Errorf("an organization named %q already exists", name)
		}
		return err
	})
	return orgID, err
}

// MakeOwner makes the account with email an owner of orgID (cmd/orgadmin
// add-owner): added as an owner if it isn't a member yet, promoted if it
// is (its organizer sessions for orgID then end, as on any role change).
// changed is false if it was already an owner.
func (m *Members) MakeOwner(ctx context.Context, orgID int64, email string) (member Member, changed bool, err error) {
	email = strings.ToLower(strings.TrimSpace(email))
	var ended [][]byte
	err = m.repo.inTx(ctx, func(tx *Repository) error {
		if err := lockOrganization(ctx, tx, orgID); err != nil {
			return err
		}
		userID, err := tx.userIDByEmail(ctx, email)
		if errors.Is(err, errNoRow) {
			return errUserNotFound
		}
		if err != nil {
			return err
		}
		added, err := tx.addMember(ctx, orgID, userID, auth.RoleOwner)
		if err != nil {
			return err
		}
		if !added {
			current, err := tx.lockMember(ctx, orgID, userID)
			if err != nil {
				return err
			}
			if current.Role != auth.RoleOwner {
				if err := tx.setRole(ctx, orgID, userID, auth.RoleOwner); err != nil {
					return err
				}
				if ended, err = tx.endMemberSessions(ctx, orgID, userID); err != nil {
					return err
				}
				changed = true
			}
		} else {
			changed = true
		}
		member, err = tx.member(ctx, orgID, userID)
		return err
	})
	m.markEnded(ctx, ended)
	return member, changed, err
}

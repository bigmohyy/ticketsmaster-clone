package auth

import (
	"context"
	"errors"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The organizer login's answers (step 6, M3).
var (
	errNotAMember = apperr.Forbidden("not_a_member",
		"This account isn't a member of that organization.")
	errNotAnOrganizer = apperr.Forbidden("not_an_organizer",
		"This account isn't a member of any organization.")
)

// errOrganizationRequired is the answer to a person in several
// organizations who didn't say which: the list to choose from, in details.
func errOrganizationRequired(ms []Membership) error {
	orgs := make([]map[string]any, len(ms))
	for i, m := range ms {
		orgs[i] = map[string]any{"org_id": m.OrgID, "org_name": m.OrgName}
	}
	return apperr.Conflict("organization_required",
		"This account belongs to several organizations: say which one with org_id.").
		WithDetails(map[string]any{"organizations": orgs})
}

// EnableOrganizerLogin gives the service the organizer sessions (step 6):
// OrgLogin, OrgLogout, and the password change and log out everywhere
// ending them too. main always calls it; a Service without it serves fans
// only (the auth tests).
func (s *Service) EnableOrganizerLogin(sessions *Sessions) error {
	if sessions == nil || sessions.createOrg == nil {
		return errors.New("auth: organizer login needs organizer sessions (NewOrgSessions)")
	}
	s.orgSessions = sessions
	return nil
}

// OrgLoginInput is an organizer login: a fan login's credentials (members
// are users, M1), and the organization to sign in to.
type OrgLoginInput struct {
	LoginInput
	// OrgID is the organization chosen; 0 if none was given.
	OrgID int64
}

// OrgLoggedIn is the result of an organizer login: the person, the
// organization and their role in it, and the new session's token.
type OrgLoggedIn struct {
	User         User
	Organization Membership
	Token        string
	Session      Session
}

// OrgLogin signs a member in to one organization (step 6, M3). The
// password checks are the fan login's, with the same counts (authenticate,
// D4). Then, with the password right:
//
//   - not a member of any organization: 403 not_an_organizer;
//   - org_id given, and not a member of it: 403 not_a_member;
//   - no org_id, and a member of exactly one: that one;
//   - no org_id, and a member of several: 409 organization_required, with
//     the list.
//
// Those answers refund the attempt (the password was right), as any
// failure after the check does; they don't reset the counts, which only a
// session does. The session records the person and the organization; a
// member's role change or removal ends it (M4).
func (s *Service) OrgLogin(ctx context.Context, in OrgLoginInput) (OrgLoggedIn, error) {
	if s.orgSessions == nil {
		return OrgLoggedIn{}, errors.New("auth: organizer login isn't enabled") // a bug in main
	}
	var out OrgLoggedIn
	err := s.authenticate(ctx, in.LoginInput, func(account userWithHash, verified string) error {
		ms, err := s.repo.memberships(ctx, account.ID)
		if err != nil {
			return err
		}
		m, err := chooseMembership(ms, in.OrgID)
		if err != nil {
			return err
		}
		token, session, err := s.orgSessions.CreateForOrg(ctx, account.ID, m.OrgID, verified)
		if err != nil {
			return err
		}
		// The role as the session's insert read it, under the membership's
		// lock: a role changed since memberships read it shows the new one.
		m.Role = session.Role
		out = OrgLoggedIn{User: account.User, Organization: m, Token: token, Session: session}
		return nil
	})
	if err != nil {
		return OrgLoggedIn{}, err
	}
	s.endOldSession(ctx, s.orgSessions, in.OldToken)
	return out, nil
}

// chooseMembership picks the organization to sign in to (M3).
func chooseMembership(ms []Membership, orgID int64) (Membership, error) {
	if len(ms) == 0 {
		return Membership{}, errNotAnOrganizer
	}
	if orgID == 0 {
		if len(ms) == 1 {
			return ms[0], nil
		}
		return Membership{}, errOrganizationRequired(ms)
	}
	for _, m := range ms {
		if m.OrgID == orgID {
			return m, nil
		}
	}
	return Membership{}, errNotAMember
}

// OrgLogout ends the organizer session token leads to. Like Logout, an
// unknown or missing token is fine.
func (s *Service) OrgLogout(ctx context.Context, token string) error {
	if token == "" || s.orgSessions == nil {
		return nil
	}
	return s.orgSessions.Delete(ctx, token)
}

// markOrgSessionsDeleted marks organizer sessions deleted in the cache,
// after a transaction that deleted them (see Sessions.MarkDeleted).
func (s *Service) markOrgSessionsDeleted(ctx context.Context, hashes [][]byte) {
	if s.orgSessions != nil {
		s.orgSessions.MarkDeleted(ctx, hashes)
	}
}

// OrgMe returns the signed-in organizer's account and organization, with
// the role the session carries (read live with the session).
func (s *Service) OrgMe(ctx context.Context, o Organizer) (User, Membership, error) {
	user, err := s.repo.userByID(ctx, o.UserID)
	if err != nil {
		return User{}, Membership{}, err
	}
	name, err := s.repo.organizationName(ctx, o.OrgID)
	if errors.Is(err, errNoOrganization) {
		return User{}, Membership{}, errUnauthenticated // deleted meanwhile; its sessions with it
	}
	if err != nil {
		return User{}, Membership{}, err
	}
	return user, Membership{OrgID: o.OrgID, OrgName: name, Role: o.Role}, nil
}

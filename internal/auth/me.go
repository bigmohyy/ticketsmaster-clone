package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// The errors of GET and PATCH /me. Their codes are part of the API
// (docs/api-design.md 3.1).
var (
	// errWrongCurrentPassword: the current password typed to change the
	// password is wrong (agreed: 403, since the fan is logged in).
	errWrongCurrentPassword = apperr.Forbidden("wrong_current_password", "The current password is wrong.")
	// errSamePassword: the new password is the current one (decided
	// 2026-11-28: logout-all already ends the other sessions).
	errSamePassword = apperr.Invalid("same_password", "The new password must be different from the current one.")
	// errNothingToChange: a PATCH /me with no field to change (decided
	// 2026-11-28: a client sending nothing has a bug).
	errNothingToChange = apperr.Invalid("nothing_to_change", "Send at least one field to change.")
	// errEmailChangeUnavailable: changing the email waits for email
	// verification (decided 2026-11-28): with no email sent, a typo would
	// lock the fan out, and there is no password reset yet to recover.
	errEmailChangeUnavailable = apperr.Invalid("email_change_unavailable", "Changing the email isn't available yet.")
	// errPasswordChangeConflict: the stored hash changed while this change
	// ran, was checked again and still matched the current password (a
	// login re-hashing it), and then changed again during the retry. That
	// second change is never checked: it may be another re-hash or another
	// device's change, so the message claims neither (found in review,
	// 2026-11-29). Rare enough that one retry is enough; the fan tries again.
	errPasswordChangeConflict = apperr.Conflict("password_change_conflict",
		"Your account changed again while your password was being changed. Please try again.")
)

// errPasswordCheckLocked is the answer once a user has typed too many
// wrong current passwords: 429 with Retry-After, like login_locked.
func errPasswordCheckLocked(retryAfter time.Duration) error {
	return apperr.TooManyRequests("password_check_locked", "Too many wrong passwords. Please try again later.", retryAfter)
}

// errPasswordChangesLimited is the answer once a user has used up their
// password change attempts (PasswordChangeLimit): 429 rate_limited, the
// code of every per-action limit, with Retry-After.
func errPasswordChangesLimited(retryAfter time.Duration) error {
	return apperr.TooManyRequests("rate_limited", "Too many password change attempts. Please try again later.", retryAfter)
}

// passwordCheckRuleName prefixes the current-password lockout's keys, one
// per user: ratelimit:password_check:v1:<user ID>.
const passwordCheckRuleName = "password_check"

// passwordChangeRuleName prefixes the password-change limit's keys, one per
// user: ratelimit:password_change:v1:<user ID>.
const passwordChangeRuleName = "password_change"

// PasswordChangeLimit holds the two counters of a password change (decided
// 2026-11-30, final), each per user, each with its own job:
//
//   - The current-password lockout (password_check): 5 wrong current
//     passwords per 15 minutes, the login lockout's numbers. It stops
//     guessing with a stolen cookie; a right password resets it.
//   - The change-attempt limit (password_change, RATE_LIMIT_PASSWORD_CHANGE,
//     20/1h by default): every attempt that ran argon2, right or wrong. It
//     protects the hashing slots: each attempt costs two argon2 hashes (the
//     current password's check and the new one's; three with the retry),
//     and with only the lockout, which a right password resets, one account
//     changing A → B → A kept slots busy until every fan's login and signup
//     got server_busy.
//
// The change-attempt limit is a lockout count, not a token bucket: a
// bucket can't give a token back, and an attempt is refunded
// (Lockout.Refund) only when no argon2 ran: hashing busy at the first
// hash, the current-password check already locked, a store or database
// error before the check, the request cancelled before any work. Once the
// current password has been compared, the attempt counts, whatever happens
// next (the new hash busy, a database error, a conflict): refunding those
// would let an attacker who overloads the hashing make his own attempts
// nearly free. It is counted after validation and before any hashing, only
// when a new password is sent (name changes are not counted), in a fixed
// window from the first attempt (at most 500 attempts, 20 × 25 windows, in
// any 24 hours), and never reset: not by a success, not by logout-all (a
// reset anyone could trigger would let a fan loop change, logout-all,
// login, about 150 changes per 10 minutes per IP).
//
// Store errors of either counter fail closed (a 500), like login's
// lockout: their fallbacks already answer from memory while redis-limits is
// down, so only a bug gets past them, and a limit silently skipped
// protects nothing.
type PasswordChangeLimit struct {
	// Changes holds the change-attempt counts. Required.
	Changes ratelimit.Lockout
	// Checks holds the current-password lockout's counts. Required.
	//
	// Each needs a memory table of its own, a ratelimit.NewMemoryCeiling, so
	// a count at its limit is never evicted (decided 2026-11-29, after
	// review): in the login lockout's table, a flood of logins from other
	// clients could push them out and unlock a guesser early. With
	// redis-limits configured, each is that Redis with its memory table as
	// the fallback.
	Checks ratelimit.Lockout
	// Rule is the change-attempt limit per user: Limit attempts per Per (at
	// least 1s).
	Rule ratelimit.Rule
}

// errHashChangedMeanwhile: the stored hash changed between the current
// password's check and the password change's write.
var errHashChangedMeanwhile = errors.New("auth: the password hash changed during the change")

// Me returns the logged-in fan's account (GET /me). userID comes from the
// session, never from the request.
func (s *Service) Me(ctx context.Context, userID int64) (User, error) {
	user, err := s.repo.userByID(ctx, userID)
	if errors.Is(err, errNoAccount) {
		return User{}, errUnauthenticated // a session can't outlive its user (the foreign key)
	}
	return user, err
}

// UpdateMeInput is a PATCH /me as sent: nil means "not sent". The service
// checks all of it (validateUpdateMe); the handler only decodes it.
type UpdateMeInput struct {
	FirstName, LastName *string
	// Email is only there to be refused: changing it waits for email
	// verification (decided 2026-11-28).
	Email           *string
	NewPassword     *string
	CurrentPassword *string
}

// UpdateMe changes the logged-in fan's names and/or password (PATCH /me).
// Names need no password. A password change needs the current one, and
// ends every session of the fan, this one included: the result then holds
// a new session for the cookie (decided 2026-11-28, option 4B: if the
// password is changed because this cookie was stolen, the thief's copy of
// it must die too). Without a password change, result.Token is "".
func (s *Service) UpdateMe(ctx context.Context, userID int64, in UpdateMeInput) (LoggedIn, error) {
	if err := s.validateUpdateMe(ctx, userID, &in); err != nil {
		return LoggedIn{}, err
	}
	if in.NewPassword != nil {
		return s.changePassword(ctx, userID, in)
	}
	user, err := s.repo.updateNames(ctx, userID, in.FirstName, in.LastName)
	if errors.Is(err, errNoAccount) {
		return LoggedIn{}, errUnauthenticated
	}
	return LoggedIn{User: user}, err
}

// validateUpdateMe is PATCH /me's one validation step, in the service like
// signup's rules (found in review, 2026-11-28: it lived in the handler, so
// another caller could store a blank name, problems came back in two
// rounds, and an overlong current password blamed new_password). It trims
// the names and reports every field problem at once, each under its own
// field. Problems with the whole request come first, on their own: an
// email (email_change_unavailable) and nothing to change
// (nothing_to_change); the same password (same_password) comes last, once
// every field is valid.
//
// For a password change it reads the account, to check the new password
// against the email and the names it will have (only names that passed
// their own checks count, like signup). Nothing is counted or hashed here.
func (s *Service) validateUpdateMe(ctx context.Context, userID int64, in *UpdateMeInput) error {
	if in.Email != nil {
		return errEmailChangeUnavailable
	}
	if in.FirstName == nil && in.LastName == nil && in.NewPassword == nil && in.CurrentPassword == nil {
		return errNothingToChange
	}
	in.FirstName, in.LastName = trimmed(in.FirstName), trimmed(in.LastName)

	problems := map[string]string{}
	for field, name := range map[string]*string{"first_name": in.FirstName, "last_name": in.LastName} {
		if name != nil {
			if p := nameProblem(*name); p != "" {
				problems[field] = p
			}
		}
	}
	switch {
	case in.CurrentPassword != nil && in.NewPassword == nil:
		problems["current_password"] = "is only needed to change the password"
	case in.NewPassword != nil && (in.CurrentPassword == nil || *in.CurrentPassword == ""):
		problems["current_password"] = "is required to change the password"
	case in.CurrentPassword != nil && passwordTooLong(*in.CurrentPassword):
		problems["current_password"] = tooLongProblem
	}

	if in.NewPassword != nil {
		account, err := s.repo.userByID(ctx, userID)
		if errors.Is(err, errNoAccount) {
			return errUnauthenticated
		}
		if err != nil {
			return err
		}
		first, last := account.FirstName, account.LastName
		if in.FirstName != nil && problems["first_name"] == "" {
			first = *in.FirstName
		}
		if in.LastName != nil && problems["last_name"] == "" {
			last = *in.LastName
		}
		if p := newPasswordProblem(*in.NewPassword, account.Email, first, last); p != "" {
			problems["new_password"] = p
		}
	}
	if len(problems) > 0 {
		return apperr.InvalidFields(problems)
	}
	if in.NewPassword != nil && norm.NFKC.String(*in.NewPassword) == norm.NFKC.String(*in.CurrentPassword) {
		return errSamePassword // compared as hashing sees them (NFKC)
	}
	return nil
}

// changePassword is UpdateMe with a new password, already validated. The
// order:
//
//  1. The password-change limit (PasswordChangeLimit), before any hashing:
//     one try counted, and refunded only if no argon2 ran.
//  2. The current password, with a lockout per user (decided 2026-11-28,
//     option 1A): whoever holds a fan's cookie could otherwise guess the
//     password here, where login's lockouts count nothing. Counted before
//     hashing, like login (Lockout.Attempt), refunded when hashing is
//     busy, reset by a right password. The 5th wrong one already answers
//     password_check_locked, like login_locked.
//  3. The new hash, outside any transaction (hashing is slow).
//  4. One transaction at READ COMMITTED (docs/api-design.md 3.5, "Password
//     change order"; writePasswordChange): ChangeUserPassword first, only
//     while the checked hash is still stored; then the names; then every
//     session of the user is deleted; then the new session is created with
//     the new hash. A login racing the change waits for its row lock and
//     finds the new hash; the delete, after the update, catches any session
//     committed before it.
//  5. If the hash had changed (0 rows), it is read and checked again, once
//     (decided 2026-11-28, after review): a login re-hashing the same
//     password with new settings changes the hash, not the password, so a
//     match means "re-hashed", and the transaction runs again; no match
//     means another device changed the password, and wrong_current_password
//     is now true. Changed again on the retry: password_change_conflict.
//     The re-check is exempt from the current-password lockout (decided
//     2026-11-30): it checks the same password, only after the first check
//     succeeded, and runs at most once per attempt, so it can't be used to
//     guess; counting it would charge a fan who typed the right password.
//     Its hash is covered by the change-attempt limit, already counted.
//  6. The deleted sessions' cache entries become "deleted" markers, so they
//     stop working at once: after the commit, and also when the commit's
//     result is unknown (decided 2026-11-30; see below).
func (s *Service) changePassword(ctx context.Context, userID int64, in UpdateMeInput) (LoggedIn, error) {
	key := strconv.FormatInt(userID, 10)
	try, err := s.changes.Attempt(ctx, s.changeRule, key)
	if err != nil {
		return LoggedIn{}, fmt.Errorf("password change limit: %w", err) // fails closed, like login's lockout
	}
	// refund gives this attempt back when no argon2 ran (PasswordChangeLimit).
	// s.refund uses context.WithoutCancel, so it works after a cancel too.
	refund := func() { s.refund(ctx, s.changes, s.changeRule, key) }
	if ctx.Err() != nil {
		refund() // counted, but the fan left before any work
		return LoggedIn{}, fmt.Errorf("password change limit: %w", ctx.Err())
	}
	if try.Locked(s.changeRule) {
		return LoggedIn{}, errPasswordChangesLimited(try.ResetIn)
	}

	stored, checked, err := s.checkCurrentPassword(ctx, userID, *in.CurrentPassword)
	if err != nil {
		if !checked {
			refund() // locked before the check, hashing busy, a failed read
		}
		return LoggedIn{}, err
	}
	// From here on the current password has been compared: the attempt counts.
	newHash, err := s.hasher.Hash(*in.NewPassword)
	if err != nil {
		return LoggedIn{}, hashingError(err) // nothing changed
	}

	for retried := false; ; retried = true {
		result, ended, err := s.writePasswordChange(ctx, userID, stored, newHash, in)
		// Whatever err says, the sessions deleteUser listed are marked
		// deleted (decided 2026-11-30): a commit whose result is unknown (the
		// connection lost during COMMIT) may have committed, and their cached
		// entries would then live up to 5 minutes. When the transaction
		// surely rolled back (an error after deleteUser, before the commit),
		// the cost is that those sessions look logged out for up to the
		// marker's 5 minutes, though Postgres still has them: accepted, an
		// error there is rare. Even if the fan leaves now, this still runs.
		s.sessions.MarkDeleted(context.WithoutCancel(ctx), ended.fan)
		s.markOrgSessionsDeleted(context.WithoutCancel(ctx), ended.org)
		if err == nil {
			return result, nil
		}
		if !errors.Is(err, errHashChangedMeanwhile) {
			return LoggedIn{}, err
		}
		if retried {
			return LoggedIn{}, errPasswordChangeConflict
		}
		stored, err = s.repo.passwordHash(ctx, userID)
		if err != nil {
			if errors.Is(err, errNoAccount) {
				// Accounts can't be deleted yet; once they can, one
				// deleted during the change ends here (found in review,
				// 2026-11-29: it would have been a 500).
				return LoggedIn{}, errUnauthenticated
			}
			return LoggedIn{}, err
		}
		// Not counted by the current-password lockout (step 5).
		ok, _, err := s.hasher.Check(*in.CurrentPassword, stored)
		if err != nil {
			return LoggedIn{}, hashingError(err)
		}
		if !ok {
			return LoggedIn{}, errWrongCurrentPassword // another device changed it
		}
	}
}

// writePasswordChange is step 4 of changePassword: the transaction. If
// stored is no longer the stored hash, it writes nothing and returns
// errHashChangedMeanwhile. The user it returns is read inside the
// transaction, after the update (found in review, 2026-11-29: the account
// read before the slow hashing missed a name change another tab committed
// meanwhile). Accepted (decided 2026-11-30): the new password was checked
// against the names as validation read them, so a name changed by another
// tab in between isn't checked against it; the rule only keeps passwords
// from containing the fan's own names, and the fan made both changes. ended
// holds the hashes of the sessions deleteUser deleted, even when err isn't
// nil (changePassword marks them). The person's organizer sessions, in
// every organization, end in the same transaction (step 6): the same
// password logs into both.
func (s *Service) writePasswordChange(ctx context.Context, userID int64, stored, newHash string,
	in UpdateMeInput) (result LoggedIn, ended endedSessions, err error) {
	err = s.repo.inTx(ctx, func(tx *Repository) error {
		changed, err := tx.changePassword(ctx, userID, stored, newHash)
		if err != nil {
			return err
		}
		if !changed {
			return errHashChangedMeanwhile
		}
		// The update holds the user row's lock, so the names read or
		// written here are the latest committed ones.
		var user User
		if in.FirstName != nil || in.LastName != nil {
			user, err = tx.updateNames(ctx, userID, in.FirstName, in.LastName)
		} else {
			user, err = tx.userByID(ctx, userID)
		}
		if err != nil {
			return err
		}
		if ended.fan, err = tx.deleteUser(ctx, userID); err != nil {
			return err
		}
		if ended.org, err = tx.deleteUserOrgSessions(ctx, userID); err != nil {
			return err
		}
		token, session, err := s.sessions.createIn(ctx, tx, userID, newHash)
		if err != nil {
			return fmt.Errorf("password change: %w", err)
		}
		result = LoggedIn{User: user, Token: token, Session: session}
		return nil
	})
	return result, ended, err
}

// checkCurrentPassword checks password against userID's stored hash, under
// the per-user lockout (see changePassword, step 2), and returns the hash
// it was checked against. checked reports whether a password was really
// compared (a right or a wrong one), for the password-change limit's
// refund: false when the check was already locked, hashing was busy, or a
// read failed.
func (s *Service) checkCurrentPassword(ctx context.Context, userID int64, password string) (stored string, checked bool, err error) {
	key := strconv.FormatInt(userID, 10)
	attempt, err := s.checks.Attempt(ctx, s.passwordCheckRule, key)
	if err != nil {
		return "", false, fmt.Errorf("password check lockout: %w", err)
	}
	if attempt.Locked(s.passwordCheckRule) {
		return "", false, errPasswordCheckLocked(attempt.ResetIn)
	}
	stored, err = s.repo.passwordHash(ctx, userID)
	if err != nil {
		s.refund(ctx, s.checks, s.passwordCheckRule, key)
		if errors.Is(err, errNoAccount) {
			return "", false, errUnauthenticated
		}
		return "", false, err
	}
	// needsRehash is ignored: the hash is about to be replaced anyway.
	ok, _, err := s.hasher.Check(password, stored)
	if err != nil {
		s.refund(ctx, s.checks, s.passwordCheckRule, key) // no password was really checked
		return "", false, hashingError(err)
	}
	if !ok {
		if attempt.Last(s.passwordCheckRule) {
			slog.WarnContext(ctx, "password check locked after repeated wrong passwords", "locked_for", attempt.ResetIn.String())
			return "", true, errPasswordCheckLocked(attempt.ResetIn)
		}
		return "", true, errWrongCurrentPassword
	}
	if err := s.checks.Reset(context.WithoutCancel(ctx), s.passwordCheckRule, key); err != nil {
		slog.WarnContext(ctx, "password check lockout reset failed", "error", err)
	}
	return stored, true, nil
}

// trimmed returns *p with surrounding spaces removed, or nil for nil.
func trimmed(p *string) *string {
	if p == nil {
		return nil
	}
	t := strings.TrimSpace(*p)
	return &t
}

// endedSessions are the hashes of the sessions a transaction deleted, fan
// and organizer, for their cache markers after it.
type endedSessions struct {
	fan, org [][]byte
}

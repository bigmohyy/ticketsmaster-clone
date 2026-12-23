package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/ratelimit"
)

// The errors fans see. Their codes are part of the API (docs/api-design.md
// 3.1).
var (
	// errInvalidCredentials is the one answer for a wrong password and for
	// an email without an account: a login must not reveal which emails
	// have accounts.
	errInvalidCredentials = apperr.Unauthorized("invalid_credentials", "The email or password is wrong.")
	errUnauthenticated    = apperr.Unauthorized("unauthenticated", "You need to log in.")
	errEmailTakenAPI      = apperr.Conflict("email_taken", "An account with this email already exists.")
	// errServerBusy: every password hashing slot is in use (ErrHasherBusy).
	errServerBusy = apperr.TooManyRequests("server_busy", "The server is busy. Please try again in a moment.", time.Second)
	// errChallengeRequired: the email is over the challenge ceiling, and the
	// login carried no valid challenge token. The frontend shows the
	// challenge (a CAPTCHA) and sends the login again with its token. No
	// Retry-After: solving the challenge is the way through, not waiting.
	// Its own code, not the global limit's challenge_required (decided
	// 2026-11-27, after review): that one means "the server is busy, try
	// again", this one "solve the challenge and send the login again", and
	// the frontend must tell them apart.
	errChallengeRequired = apperr.TooManyRequests("login_challenge_required",
		"Please complete the check that you're not a robot, then log in again.", 0)
)

// errLoginLocked is the answer while an email + IP is locked out.
func errLoginLocked(retryAfter time.Duration) error {
	return apperr.TooManyRequests("login_locked", "Too many failed logins. Please try again later.", retryAfter)
}

// errPasswordTooLong is the answer for a password over maxPasswordBytes,
// the same 400 the request validation gives.
func errPasswordTooLong() error {
	return apperr.InvalidFields(map[string]string{"password": tooLongProblem})
}

// lockoutRuleName prefixes the lockout's keys: ratelimit:login_fail:v1:….
const lockoutRuleName = "login_fail"

// challengeRuleName prefixes the challenge ceiling's keys, one per email:
// ratelimit:login_email:v1:<email HMAC>.
const challengeRuleName = "login_email"

// minKeySecret is the shortest HMAC key accepted for lockout keys.
const minKeySecret = 32

// Service is fan signup, login, logout and the fan's own account (me.go):
// the rules, with no HTTP.
type Service struct {
	repo          *Repository
	sessions      *Sessions
	hasher        *PasswordHasher
	lockout       ratelimit.Lockout // the email + IP lockout
	ceiling       ratelimit.Lockout // the per-email challenge ceiling
	lockoutRule   ratelimit.LockoutRule
	challengeRule ratelimit.LockoutRule
	// passwordCheckRule limits wrong current passwords on PATCH /me, per
	// user, in the lockout's store, with the login lockout's numbers.
	passwordCheckRule ratelimit.LockoutRule
	// changes counts password changes per user (PATCH /me), under
	// changeRule; checks counts wrong current passwords, under
	// passwordCheckRule (PasswordChangeLimit).
	changes    ratelimit.Lockout
	changeRule ratelimit.LockoutRule
	checks     ratelimit.Lockout
	// challengeTimeout bounds one challenge check: challengeVerifyTimeout
	// (tests make it shorter).
	challengeTimeout time.Duration
	challenges       ChallengeVerifier // nil: no challenge can be passed
	keySecret        []byte
	// orgSessions are the organizer sessions (step 6), set by
	// EnableOrganizerLogin; nil until then.
	orgSessions *Sessions
	hooks       testHooks // its functions are unset in production
}

// testHooks are points where a test can make something happen at an exact
// moment (as checkout's). Its functions are unset in production, and set
// only from test code (export_test.go).
type testHooks struct {
	// beforeOrgSessionsDelete runs inside LogoutAll's transaction, after the
	// fan delete; an error it returns fails the transaction there (proves
	// the two deletes are one transaction).
	beforeOrgSessionsDelete func() error
}

// LockoutPolicy is how many wrong passwords lock an email + IP out, and
// for how long (LOGIN_LOCKOUT_FAILURES, LOGIN_LOCKOUT_DURATION); and how
// many failed logins of one email, from any IPs, within ChallengeWindow
// make its logins need a challenge (LOGIN_CHALLENGE_FAILURES,
// LOGIN_CHALLENGE_WINDOW; see Login).
type LockoutPolicy struct {
	Failures          int
	Duration          time.Duration
	ChallengeFailures int
	ChallengeWindow   time.Duration
}

// ChallengeVerifier checks a challenge token (a solved CAPTCHA) that a
// login carries once its email is over the challenge ceiling. remoteIP is
// the client's address (invalid if unknown), which providers use as a
// signal. An error means the check couldn't be made (the provider is
// unreachable), not that the token is wrong. An error must never contain
// the token: the login logs it (challengePassed).
type ChallengeVerifier interface {
	Verify(ctx context.Context, token string, remoteIP netip.Addr) (bool, error)
}

// NewService returns the auth service. keySecret is the HMAC key for the
// emails in lockout keys (RATE_LIMIT_KEY_SECRET, or a random one made at
// startup when there is no limits Redis): at least 32 bytes. challenges
// checks challenge tokens; nil means none can be passed, so an email over
// the challenge ceiling can't log in until its window ends (main refuses
// that in production).
//
// lockout holds the email + IP lockout, ceiling the per-email challenge
// ceiling. In memory they must be separate tables (decided 2026-11-27,
// after review): a full table evicts the window that ends soonest, so in
// a shared one, the ceiling's 24-hour counts (one per account that failed
// a login) would push out the 15-minute lockouts, active ones too,
// and unlock guessers early. In Redis they may share the server (it never
// evicts). changes.Changes and changes.Checks need tables of their own
// too (see PasswordChangeLimit).
func NewService(repo *Repository, sessions *Sessions, hasher *PasswordHasher,
	lockout, ceiling ratelimit.Lockout, policy LockoutPolicy, keySecret []byte, challenges ChallengeVerifier,
	changes PasswordChangeLimit) (*Service, error) {
	if len(keySecret) < minKeySecret {
		return nil, fmt.Errorf("auth: the lockout key secret must be at least %d bytes", minKeySecret)
	}
	changeRule := ratelimit.LockoutRule{Name: passwordChangeRuleName, Failures: changes.Rule.Limit, Window: changes.Rule.Per}
	if changes.Changes == nil || changes.Checks == nil {
		return nil, errors.New("auth: the password change limit needs both stores")
	}
	if err := changeRule.Validate(); err != nil {
		return nil, fmt.Errorf("auth: the password change limit: %w", err)
	}
	lockoutRule := ratelimit.LockoutRule{Name: lockoutRuleName, Failures: policy.Failures, Window: policy.Duration}
	challengeRule := ratelimit.LockoutRule{Name: challengeRuleName, Failures: policy.ChallengeFailures, Window: policy.ChallengeWindow}
	// The stores' own check (at least 1 failure, a window of at least 1s),
	// here at startup: a window of, say, 500ms passed a "> 0" check and
	// then failed every login with a 500 (found in review, 2026-11-27).
	if err := lockoutRule.Validate(); err != nil {
		return nil, fmt.Errorf("auth: the login lockout: %w", err)
	}
	if err := challengeRule.Validate(); err != nil {
		return nil, fmt.Errorf("auth: the challenge ceiling: %w", err)
	}
	return &Service{
		repo: repo, sessions: sessions, hasher: hasher, lockout: lockout, ceiling: ceiling,
		lockoutRule:       lockoutRule,
		challengeRule:     challengeRule,
		passwordCheckRule: ratelimit.LockoutRule{Name: passwordCheckRuleName, Failures: policy.Failures, Window: policy.Duration},
		challenges:        challenges,
		changes:           changes.Changes,
		changeRule:        changeRule,
		checks:            changes.Checks,
		challengeTimeout:  challengeVerifyTimeout,
		keySecret:         keySecret,
	}, nil
}

// LoginInput is a login: the credentials, and where it comes from.
type LoginInput struct {
	Email, Password string
	// Client is the rate limit key of the caller's IP (an IPv6 /64 counts
	// as one client), for the email + IP lockout.
	Client string
	// RemoteIP is the caller's address, for the challenge provider
	// (invalid if unknown).
	RemoteIP netip.Addr
	// OldToken is the session cookie the request carried, if any.
	OldToken string
	// ChallengeToken is a solved challenge, sent after a
	// login_challenge_required answer; "" if none.
	ChallengeToken string
}

// SignupInput is a validated signup: the password checked against the
// rules (see signupRequest). Signup normalizes the email and trims the
// names itself too, so the account never depends on its caller for that.
type SignupInput struct {
	Email, Password, FirstName, LastName string
}

// LoggedIn is the result of a signup or login: the fan, and the new
// session's token for the cookie.
type LoggedIn struct {
	User    User
	Token   string
	Session Session
}

// Signup creates an account and logs it in (agreed: signup also logs in).
// oldToken is the session cookie the request already carried, if any: it
// is ended, so a browser that signs up while logged in keeps no orphaned
// session (decided 2026-11-24, like Login).
//
// The password is hashed before the account is created, so an email that
// is taken takes as long as one that isn't. (The 409 still says the email
// has an account: an accepted trade-off, docs/api-design.md 3.1.)
//
// The account and its first session are created in one transaction (found
// in review, 2026-11-24): otherwise a session that failed after the account
// was stored would answer 500, and the retry 409 email_taken, to a fan who
// never got logged in. CreateSession's FOR SHARE read of the new user row
// is in the same transaction, so it doesn't wait for anything.
func (s *Service) Signup(ctx context.Context, in SignupInput, oldToken string) (LoggedIn, error) {
	if passwordTooLong(in.Password) {
		return LoggedIn{}, errPasswordTooLong()
	}
	in.Email = normalizeEmail(in.Email)
	in.FirstName, in.LastName = strings.TrimSpace(in.FirstName), strings.TrimSpace(in.LastName)

	hash, err := s.hasher.Hash(in.Password)
	if err != nil {
		return LoggedIn{}, hashingError(err)
	}
	var result LoggedIn
	err = s.repo.inTx(ctx, func(tx *Repository) error {
		user, err := tx.createUser(ctx, in.Email, hash, in.FirstName, in.LastName)
		if err != nil {
			return err
		}
		token, session, err := s.sessions.createIn(ctx, tx, user.ID, hash)
		if err != nil {
			return fmt.Errorf("signup: %w", err)
		}
		result = LoggedIn{User: user, Token: token, Session: session}
		return nil
	})
	if errors.Is(err, errEmailTaken) {
		return LoggedIn{}, errEmailTakenAPI
	}
	if err != nil {
		return LoggedIn{}, err
	}
	s.endOldSession(ctx, s.sessions, oldToken)
	return result, nil
}

// Login checks an email and password and starts a session (see
// LoginInput).
//
// The order is binding (docs/api-design.md 3.5, "Login order"):
//
//  1. The email + IP lockout is checked with a read that counts nothing
//     and stores nothing (Lockout.Peek). Already locked, the login is
//     refused at once, without a Postgres read or any hashing: a
//     locked-out guesser costs one store call.
//
//  2. The account is looked up. An email without an account gets the same
//     work (CheckNoAccount) and the same 401 as a wrong password, and
//     nothing is counted for it, neither the lockout nor the ceiling
//     (decided 2026-11-27, after review): logins for made-up emails leave
//     no key in the limits Redis and, in memory, can't push real lockouts
//     out of the table. They are still capped per IP (RATE_LIMIT_LOGIN,
//     30/10m). Accepted: an email without an account never locks, so 5
//     failures tell whether an email has an account, as signup's 409
//     email_taken already does in one request (docs/api-design.md 3.1).
//
//  3. For an email with an account, the attempt is counted, before any
//     hashing, in one atomic step (Lockout.Attempt). Over the limit (a
//     burst that passed step 1 together), it is refused at once. Counting
//     first, not after a wrong password, is what holds the limit under a
//     burst: with "check, then count the failure", every request in flight
//     passed the check while the count was still low, and 30 parallel
//     guesses got 12 passwords checked, bounded only by the hashing slots
//     (found in review, 2026-11-24). Now at most 5 per window reach a
//     password check (a late refund can move one of a window's unused 5
//     into the next: accepted, see ratelimit.Lockout's Refund).
//
//  4. The attempt is also counted for the email alone, from any IP: the
//     challenge ceiling (decided 2026-11-27, after review). The email + IP
//     lockout lets an attacker with many IPs try 5
//     passwords per IP per 15 minutes against one account (credential
//     stuffing). Past LOGIN_CHALLENGE_FAILURES (100) in
//     LOGIN_CHALLENGE_WINDOW (24h), the login needs a valid challenge
//     token: without one it is refused with 429 login_challenge_required,
//     before any hashing, and both attempts are refunded (no password was
//     checked). With one, it goes on as usual, so a real fan always gets
//     through: the ceiling asks for proof of a human instead of locking, so
//     nobody can lock a fan out on purpose (the reason the lockout is per
//     email + IP, decided 2026-11-22). A successful login resets it, like
//     the lockout.
//
//     It is counted after the lookup, only for real accounts (decided
//     2026-11-27, after review: option d, reusing the lookup, no new
//     query): logins for made-up emails leave no 24-hour count, so they
//     can't fill the limits Redis (sized per account) or, in memory, push
//     real accounts' counts out. Accepted: past the ceiling, an email with
//     an account asks for a challenge and one without doesn't, so 100
//     failures tell whether an email has an account; signup's 409
//     email_taken already tells it in one request (docs/api-design.md 3.1).
//     The two counts' store calls, which made-up emails skip, are well
//     inside the hashing's spread.
//
//  5. The password.
//
//  6. A re-hash if the stored settings are old, on its own, never in a
//     transaction with CreateSession (that would deadlock).
//
//  7. The session, created only while the verified hash is still stored.
//
// An attempt that checked no password (the hasher was busy, the database
// failed) is refunded, so a fan who saw server_busy isn't locked out by
// it. A wrong last attempt (the 5th) already answers login_locked (decided
// 2026-11-24): the fan learns at once, instead of on one more try. A right
// password logs in on any allowed attempt, the 5th included, and resets
// the count.
//
// email is normalized here too (the request validation already did it):
// the account looked up and the lockout key must not depend on the caller.
func (s *Service) Login(ctx context.Context, in LoginInput) (LoggedIn, error) {
	var out LoggedIn
	err := s.authenticate(ctx, in, func(account userWithHash, verified string) error {
		token, session, err := s.sessions.Create(ctx, account.ID, verified)
		if err != nil {
			return err
		}
		out = LoggedIn{User: account.User, Token: token, Session: session}
		return nil
	})
	if err != nil {
		return LoggedIn{}, err
	}
	s.endOldSession(ctx, s.sessions, in.OldToken)
	return out, nil
}

// authenticate is the login's checks, steps 1 to 6 above, shared by the
// fan login (Login) and the organizer login (OrgLogin, step 6): one
// password, so one set of counts (D4, decided 2026-12-22: the two logins
// share the lockout and the challenge ceiling, so they can't double an
// attacker's guesses). Step 7 is startSession, given the verified account
// and the password hash it checked: it creates the session of its kind and
// returns errPasswordChanged if the hash (or, for an organizer, the
// membership) changed meanwhile, which answers 401. Any error from it
// refunds the attempts, the password having been right; an apperr from it
// is the answer (the organizer login's choice of organization). Only when
// it succeeds are the counts reset.
func (s *Service) authenticate(ctx context.Context, in LoginInput, startSession func(account userWithHash, verified string) error) error {
	if passwordTooLong(in.Password) {
		return errPasswordTooLong() // before any count: it can't be a guess
	}
	email := normalizeEmail(in.Email)
	key, emailKey := s.lockoutKey(email, in.Client), s.emailKey(email)
	seen, err := s.lockout.Peek(ctx, s.lockoutRule, key)
	if err != nil {
		return fmt.Errorf("login lockout: %w", err)
	}
	if seen.Exhausted(s.lockoutRule) {
		return errLoginLocked(seen.ResetIn) // no Postgres read
	}
	account, err := s.repo.userByEmail(ctx, email)
	if errors.Is(err, errNoUser) {
		// The same work as a wrong password, and nothing counted.
		if err := s.hasher.CheckNoAccount(in.Password); err != nil {
			return hashingError(err)
		}
		return errInvalidCredentials
	}
	if err != nil {
		return err
	}

	attempt, err := s.lockout.Attempt(ctx, s.lockoutRule, key)
	if err != nil {
		return fmt.Errorf("login lockout: %w", err)
	}
	if attempt.Locked(s.lockoutRule) {
		return errLoginLocked(attempt.ResetIn) // a burst passed the peek together
	}
	// refund takes back both attempts, for a login that checked no password.
	refund := func() {
		s.refund(ctx, s.lockout, s.lockoutRule, key)
		s.refund(ctx, s.ceiling, s.challengeRule, emailKey)
	}
	emailAttempt, err := s.ceiling.Attempt(ctx, s.challengeRule, emailKey)
	if err != nil {
		s.refund(ctx, s.lockout, s.lockoutRule, key)
		return fmt.Errorf("login challenge ceiling: %w", err)
	}
	if emailAttempt.Locked(s.challengeRule) && !s.challengePassed(ctx, in) {
		refund()
		return errChallengeRequired
	}

	ok, needsRehash, err := s.hasher.Check(in.Password, account.PasswordHash)
	if err != nil {
		// No answer (the hasher is busy, or the stored hash is unreadable):
		// no password was really checked.
		refund()
		return hashingError(err)
	}
	if !ok {
		return s.loginFailed(ctx, attempt)
	}

	verified := account.PasswordHash
	if needsRehash {
		verified = s.rehash(ctx, account, in.Password)
	}
	err = startSession(account, verified)
	if errors.Is(err, errPasswordChanged) {
		// The password changed between the check and now (or, rarely,
		// another login re-hashed it: an accepted false 401). Refunded, not
		// a failure: this password was right a moment ago.
		refund()
		return errInvalidCredentials
	}
	if err != nil {
		refund() // the password was right
		return fmt.Errorf("login: %w", err)
	}

	// Without the request's cancellation, like refund: a fan who closes the
	// tab right after logging in must not keep their failure counts.
	for _, r := range []struct {
		store ratelimit.Lockout
		rule  ratelimit.LockoutRule
		key   string
	}{{s.lockout, s.lockoutRule, key}, {s.ceiling, s.challengeRule, emailKey}} {
		if err := r.store.Reset(context.WithoutCancel(ctx), r.rule, r.key); err != nil {
			slog.WarnContext(ctx, "login lockout reset failed", "rule", r.rule.Name, "user_id", account.ID, "error", err)
		}
	}
	return nil
}

// challengeVerifyTimeout bounds one challenge check (decided 2026-11-27,
// after review): a slow provider must not hold the login for the whole
// request timeout (REQUEST_TIMEOUT, 10s). Past it, the check failed, and
// the ceiling fails closed.
const challengeVerifyTimeout = 3 * time.Second

// challengePassed reports whether the login carries a challenge token the
// verifier accepts. No token, no verifier, a refused token, or a verifier
// that can't be reached or answer within challengeVerifyTimeout all count
// as not passed: the ceiling fails closed (an email under attack stays
// protected while the provider is down; a real fan retries the
// challenge). A failed check is logged.
func (s *Service) challengePassed(ctx context.Context, in LoginInput) bool {
	if in.ChallengeToken == "" || s.challenges == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, s.challengeTimeout)
	defer cancel()
	ok, err := s.challenges.Verify(ctx, in.ChallengeToken, in.RemoteIP)
	if err != nil {
		slog.WarnContext(ctx, "login challenge check failed; the login is refused", "error", err)
		return false
	}
	return ok
}

// loginFailed is the answer to a wrong password, already counted by
// attempt: 401, or 429 login_locked when it was the last attempt allowed.
func (s *Service) loginFailed(ctx context.Context, attempt ratelimit.Attempt) error {
	if attempt.Last(s.lockoutRule) {
		slog.WarnContext(ctx, "login locked out after repeated failures", "locked_for", attempt.ResetIn.String())
		return errLoginLocked(attempt.ResetIn)
	}
	return errInvalidCredentials
}

// refund takes back an attempt that checked no password: a login's, a
// current-password check's, or a password change's (which also gives back
// one that failed on our side). It runs even if the request was cancelled
// (the fan left): the attempt was counted all the same. It never fails the
// request: a refund that is lost makes a lockout one attempt early at
// worst. The log names the rule, so it says which lockout it was.
func (s *Service) refund(ctx context.Context, store ratelimit.Lockout, rule ratelimit.LockoutRule, key string) {
	if err := store.Refund(context.WithoutCancel(ctx), rule, key); err != nil {
		slog.WarnContext(ctx, "lockout refund failed", "rule", rule.Name, "error", err)
	}
}

// rehash stores a fresh hash of a password whose stored hash uses old
// settings, and returns the hash that is stored now. It never fails the
// login: if hashing is busy or the write fails, the old hash stays, and
// the next login tries again. If the password changed meanwhile, nothing is
// written (RehashUserPassword) and the old hash is returned, so
// CreateSession then refuses.
func (s *Service) rehash(ctx context.Context, account userWithHash, password string) string {
	fresh, err := s.hasher.Hash(password)
	if err != nil {
		slog.InfoContext(ctx, "password re-hash skipped", "user_id", account.ID, "error", err)
		return account.PasswordHash
	}
	changed, err := s.repo.rehashPassword(ctx, account.ID, account.PasswordHash, fresh)
	if err != nil {
		slog.WarnContext(ctx, "password re-hash failed", "user_id", account.ID, "error", err)
		return account.PasswordHash
	}
	if !changed {
		return account.PasswordHash
	}
	return fresh
}

// Logout ends the session token leads to. An unknown, expired or missing
// token is fine: logging out is always safe to repeat.
func (s *Service) Logout(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	return s.sessions.Delete(ctx, token)
}

// LogoutAll ends every session of userID (log out everywhere). The route
// sits behind RequireUser, so userID is the logged-in fan's.
//
// It resets nothing (decided 2026-11-30): not the change-attempt limit,
// which nothing resets (see PasswordChangeLimit), and not the
// current-password lockout. After a theft, logout-all ends the thief's
// cookie at once; if the thief locked the current-password check, the fan
// waits at most its 15 minutes to change the password. A reset here was
// tried and dropped: a stale cookie still served from the cache could
// trigger it again and again.
//
// It also ends the person's organizer sessions, in every organization
// (step 6): "everywhere" means every session of the account. Both kinds
// are deleted in one transaction, so a failure ends neither (the fan can
// simply try again) instead of leaving organizer sessions alive behind a
// success-looking fan logout. Like the password change, both kinds are
// marked in the cache after the transaction, whatever its outcome (see
// changePassword).
func (s *Service) LogoutAll(ctx context.Context, userID int64) error {
	var ended endedSessions
	err := s.repo.inTx(ctx, func(tx *Repository) error {
		var err error
		if ended.fan, err = tx.deleteUser(ctx, userID); err != nil {
			return err
		}
		if h := s.hooks.beforeOrgSessionsDelete; h != nil {
			if err := h(); err != nil {
				return err
			}
		}
		ended.org, err = tx.deleteUserOrgSessions(ctx, userID)
		return err
	})
	s.sessions.MarkDeleted(context.WithoutCancel(ctx), ended.fan)
	s.markOrgSessionsDeleted(context.WithoutCancel(ctx), ended.org)
	if err != nil {
		return fmt.Errorf("log out everywhere: %w", err)
	}
	return nil
}

// endOldSession ends the session a browser had before logging in again.
// It never fails the login: a session it can't end expires by itself.
func (s *Service) endOldSession(ctx context.Context, sessions *Sessions, oldToken string) {
	if oldToken == "" {
		return
	}
	if err := sessions.Delete(ctx, oldToken); err != nil {
		slog.WarnContext(ctx, "ending the previous session failed", "error", err)
	}
}

// lockoutKey is the lockout's key for an email + IP: emailKey, then the
// client's IP key.
func (s *Service) lockoutKey(email, client string) string {
	return s.emailKey(email) + ":" + client
}

// emailKey is HMAC-SHA256(secret, email) in hex, for the email's part of
// the lockout keys and the challenge ceiling's key. The HMAC keeps
// addresses out of Redis, and unlike a plain hash it can't be reversed by
// hashing a list of known emails (decided 2026-11-22, B5). email is
// already normalized (Login does it), so "Fan@x.com" and "fan@x.com"
// share one count.
func (s *Service) emailKey(email string) string {
	mac := hmac.New(sha256.New, s.keySecret)
	mac.Write([]byte(email))
	return hex.EncodeToString(mac.Sum(nil))
}

// hashingError turns a PasswordHasher error into the answer: 429
// server_busy when every slot is taken, else a 500 (a stored hash that
// can't be read is a bug or corrupted data).
func hashingError(err error) error {
	if errors.Is(err, ErrHasherBusy) {
		return errServerBusy
	}
	return fmt.Errorf("password hash: %w", err)
}

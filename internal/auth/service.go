package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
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

// errWrongPassword is checkPassword's "no": a wrong password, or an email
// without an account. Never returned to fans as it is.
var errWrongPassword = errors.New("auth: wrong password")

// lockoutRuleName prefixes the lockout's keys: ratelimit:login_fail:v1:….
const lockoutRuleName = "login_fail"

// minKeySecret is the shortest HMAC key accepted for lockout keys.
const minKeySecret = 32

// Service is fan signup, login and logout: the rules, with no HTTP.
type Service struct {
	repo        *Repository
	sessions    *Sessions
	hasher      *PasswordHasher
	lockout     ratelimit.Lockout
	lockoutRule ratelimit.LockoutRule
	keySecret   []byte
}

// LockoutPolicy is how many wrong passwords lock an email + IP out, and
// for how long (LOGIN_LOCKOUT_FAILURES, LOGIN_LOCKOUT_DURATION).
type LockoutPolicy struct {
	Failures int
	Duration time.Duration
}

// NewService returns the auth service. keySecret is the HMAC key for the
// emails in lockout keys (RATE_LIMIT_KEY_SECRET, or a random one made at
// startup when there is no limits Redis): at least 32 bytes.
func NewService(repo *Repository, sessions *Sessions, hasher *PasswordHasher,
	lockout ratelimit.Lockout, policy LockoutPolicy, keySecret []byte) (*Service, error) {
	if len(keySecret) < minKeySecret {
		return nil, fmt.Errorf("auth: the lockout key secret must be at least %d bytes", minKeySecret)
	}
	return &Service{
		repo: repo, sessions: sessions, hasher: hasher, lockout: lockout,
		lockoutRule: ratelimit.LockoutRule{Name: lockoutRuleName, Failures: policy.Failures, Window: policy.Duration},
		keySecret:   keySecret,
	}, nil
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
	s.endOldSession(ctx, oldToken)
	return result, nil
}

// Login checks an email and password and starts a session. client is the
// rate limit key of the caller's IP (an IPv6 /64 counts as one client);
// oldToken is the session cookie the request carried, if any.
//
// The order is binding (docs/api-design.md 3.5, "Login order"):
//
//  1. The attempt is counted, before any hashing, in one atomic step
//     (Lockout.Attempt). Over the limit, it is refused at once: a
//     locked-out guesser costs no CPU. Counting first, not after a wrong
//     password, is what holds the limit under a burst: with "check, then
//     count the failure", every request in flight passed the check while
//     the count was still low, and 30 parallel guesses got 12 passwords
//     checked, bounded only by the hashing slots (found in review,
//     2026-11-24). Now at most 5 per window reach a password check (a late
//     refund can move one of a window's unused 5 into the next: accepted,
//     see ratelimit.Lockout's Refund).
//  2. The account and its password. An email without an account gets the
//     same work (CheckNoAccount), the same count and the same answer as a
//     wrong password: neither the time, the lockout nor the error tells
//     which emails have accounts.
//  3. A re-hash if the stored settings are old, on its own, never in a
//     transaction with CreateSession (that would deadlock).
//  4. The session, created only while the verified hash is still stored.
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
func (s *Service) Login(ctx context.Context, email, password, client, oldToken string) (LoggedIn, error) {
	if passwordTooLong(password) {
		return LoggedIn{}, errPasswordTooLong() // before any count: it can't be a guess
	}
	email = normalizeEmail(email)
	key := s.lockoutKey(email, client)
	attempt, err := s.lockout.Attempt(ctx, s.lockoutRule, key)
	if err != nil {
		return LoggedIn{}, fmt.Errorf("login lockout: %w", err)
	}
	if attempt.Locked(s.lockoutRule) {
		return LoggedIn{}, errLoginLocked(attempt.ResetIn)
	}

	account, needsRehash, err := s.checkPassword(ctx, email, password)
	if errors.Is(err, errWrongPassword) {
		return LoggedIn{}, s.loginFailed(ctx, attempt)
	}
	if err != nil {
		s.refund(ctx, key)
		return LoggedIn{}, err
	}

	verified := account.PasswordHash
	if needsRehash {
		verified = s.rehash(ctx, account, password)
	}
	token, session, err := s.sessions.Create(ctx, account.ID, verified)
	if errors.Is(err, errPasswordChanged) {
		// The password changed between the check and now (or, rarely,
		// another login re-hashed it: an accepted false 401). Refunded, not
		// a failure: this password was right a moment ago.
		s.refund(ctx, key)
		return LoggedIn{}, errInvalidCredentials
	}
	if err != nil {
		s.refund(ctx, key) // the password was right
		return LoggedIn{}, fmt.Errorf("login: %w", err)
	}

	// Without the request's cancellation, like refund: a fan who closes the
	// tab right after logging in must not keep their failure count.
	if err := s.lockout.Reset(context.WithoutCancel(ctx), s.lockoutRule, key); err != nil {
		slog.WarnContext(ctx, "login lockout reset failed", "user_id", account.ID, "error", err)
	}
	s.endOldSession(ctx, oldToken)
	return LoggedIn{User: account.User, Token: token, Session: session}, nil
}

// checkPassword finds email's account and checks password against it.
// errWrongPassword means a wrong password or an email without an account,
// after the same work either way. Any other error (the hasher is busy, the
// database failed, a stored hash is unreadable) means no answer: no
// password was really checked.
func (s *Service) checkPassword(ctx context.Context, email, password string) (account userWithHash, needsRehash bool, err error) {
	account, err = s.repo.userByEmail(ctx, email)
	if errors.Is(err, errNoUser) {
		if err := s.hasher.CheckNoAccount(password); err != nil {
			return userWithHash{}, false, hashingError(err)
		}
		return userWithHash{}, false, errWrongPassword
	}
	if err != nil {
		return userWithHash{}, false, err
	}
	ok, needsRehash, err := s.hasher.Check(password, account.PasswordHash)
	if err != nil {
		return userWithHash{}, false, hashingError(err)
	}
	if !ok {
		return userWithHash{}, false, errWrongPassword
	}
	return account, needsRehash, nil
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

// refund takes back the attempt of a login that checked no password. It
// runs even if the request was cancelled (the fan left): the attempt was
// counted all the same. It never fails the login: a refund that is lost
// makes a lockout one attempt early at worst.
func (s *Service) refund(ctx context.Context, key string) {
	if err := s.lockout.Refund(context.WithoutCancel(ctx), s.lockoutRule, key); err != nil {
		slog.WarnContext(ctx, "login lockout refund failed", "error", err)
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

// LogoutAll ends every session of the fan logged in with token.
//
// Until the session middleware exists (build step 6), it finds the fan
// itself from the token; step 6 moves the route behind RequireUser.
func (s *Service) LogoutAll(ctx context.Context, token string) error {
	session, err := s.sessions.Lookup(ctx, token)
	if errors.Is(err, ErrNoSession) {
		return errUnauthenticated
	}
	if err != nil {
		return err
	}
	return s.sessions.DeleteAll(ctx, session.UserID)
}

// endOldSession ends the session a browser had before logging in again.
// It never fails the login: a session it can't end expires by itself.
func (s *Service) endOldSession(ctx context.Context, oldToken string) {
	if oldToken == "" {
		return
	}
	if err := s.sessions.Delete(ctx, oldToken); err != nil {
		slog.WarnContext(ctx, "ending the previous session failed", "error", err)
	}
}

// lockoutKey is the lockout's key for an email + IP:
// HMAC-SHA256(secret, email) in hex, then the client's IP key. The HMAC
// keeps addresses out of Redis, and unlike a plain hash it can't be
// reversed by hashing a list of known emails (decided 2026-11-22, B5).
func (s *Service) lockoutKey(email, client string) string {
	mac := hmac.New(sha256.New, s.keySecret)
	mac.Write([]byte(email))
	return hex.EncodeToString(mac.Sum(nil)) + ":" + client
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

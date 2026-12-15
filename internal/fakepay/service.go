// Package fakepay is a fake payment provider for development and tests
// (step 5; docs/api-design.md "Step 5 design" 5.5): checkout sessions a
// "fan" completes through a JSON endpoint, and signed webhooks to the
// merchant (our API), delivered from an outbox with retries. It plays a
// separate company: its own schema, its own settings, its own secrets, and
// it imports no feature package of ours (only platform).
package fakepay

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	fpdb "github.com/bigmohyy/ticketsmaster-clone/internal/fakepay/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
)

// The event types fakepay sends, exactly these four (decided 2026-12-14).
const (
	EventSucceeded = "payment.succeeded"
	EventFailed    = "payment.failed" // declined
	EventExpired   = "payment.expired"
	EventRefunded  = "payment.refunded"
)

// Session statuses.
const (
	StatusOpen     = "open"
	StatusPaid     = "paid"
	StatusDeclined = "declined"
	StatusExpired  = "expired"
	StatusRefunded = "refunded"
)

// Outcomes of POST /sessions/{id}/complete.
const (
	OutcomeSucceeded = "succeeded"
	OutcomeDeclined  = "declined"
)

const (
	// EndpointID is fakepay's one webhook endpoint: a fixed ID, so two
	// instances starting together upsert the same row (EnsureEndpoint).
	EndpointID int64 = 1
	// expireBatchSize is how many sessions one expiry transaction ends.
	expireBatchSize = 100
	// maxSessionLifetime bounds a session's expiry: at most this far ahead.
	maxSessionLifetime = 24 * time.Hour
)

var (
	errSessionNotFound     = apperr.NotFound("session_not_found", "No such checkout session.")
	errSessionNotOpen      = apperr.Conflict("session_not_open", "The checkout session is no longer open.")
	errSessionExpired      = apperr.Gone("session_expired", "The checkout session has expired.")
	errSessionNotPaid      = apperr.Conflict("session_not_paid", "Only a paid session can be refunded.")
	errIdempotencyConflict = apperr.Conflict("idempotency_conflict", "A session with this reference exists with another amount or currency.")
	errEventNotFound       = apperr.NotFound("event_not_found", "No such event.")
	errEventPending        = apperr.Conflict("event_pending", "The event is still being delivered.")
	errEndpointNotFound    = apperr.NotFound("endpoint_not_found", "No webhook endpoint is configured.")
	errEndpointDisabled    = apperr.Conflict("endpoint_disabled", "The webhook endpoint is disabled: enable it first (POST /endpoint/enable).")
)

// Conn is what the service and the delivery worker work through: the pool,
// or a transaction (a test's: then every transaction of theirs is a
// savepoint inside it).
type Conn interface {
	fpdb.DBTX
	database.Beginner
}

// Service runs the sessions: create, complete, refund, expire. Each change
// to a session and the event reporting it are written in one transaction
// (the outbox), so an event is never lost nor sent for a change that rolled
// back.
type Service struct {
	conn        Conn
	q           *fpdb.Queries
	endpointID  int64
	publicURL   string
	retryWindow time.Duration    // each queued event's retry window
	now         func() time.Time // judges a new session's expiry
	expireBatch int32
}

// NewService returns the service for the endpoint endpointID; publicURL
// prefixes the sessions' checkout URLs; retryWindow is the delivery
// policy's (each event it queues is retried that long).
func NewService(conn Conn, endpointID int64, publicURL string, retryWindow time.Duration) *Service {
	return &Service{
		conn: conn, q: fpdb.New(conn), endpointID: endpointID, publicURL: publicURL,
		retryWindow: retryWindow, now: time.Now, expireBatch: expireBatchSize,
	}
}

// EnsureEndpoint points the endpoint id (EndpointID in production) at url
// with secret, creating it the first time, and enables it again (decided
// 2026-12-14: one row, set at startup; a restart re-enables an endpoint
// disabled after failures). One upsert on a fixed ID, so two instances
// starting together can't create two rows.
func EnsureEndpoint(ctx context.Context, conn Conn, id int64, url, secret string) error {
	if err := fpdb.New(conn).UpsertEndpoint(ctx, fpdb.UpsertEndpointParams{ID: id, Url: url, Secret: secret}); err != nil {
		return fmt.Errorf("ensure endpoint: %w", err)
	}
	return nil
}

// EnableEndpoint enables the endpoint again after it was disabled, its
// failures forgotten (POST /endpoint/enable). Events that waited past
// their retry window are exhausted by then: send them with ResendEvent.
func (s *Service) EnableEndpoint(ctx context.Context) error {
	n, err := s.q.EnableEndpoint(ctx, s.endpointID)
	if err != nil {
		return fmt.Errorf("enable endpoint: %w", err)
	}
	if n == 0 {
		return errEndpointNotFound
	}
	return nil
}

// ResentEvent is an event queued again.
type ResentEvent struct {
	ID     string
	Type   string
	Status string
}

// ResendEvent sends a delivered or exhausted event of the endpoint again
// (POST /events/{id}/resend): due now, one copy, a new retry window. While
// the endpoint is disabled it is 409 endpoint_disabled (second review: the
// event would only wait there, its window running); a pending event is 409
// event_pending (it is being sent already); an unknown one, or another
// endpoint's, 404 event_not_found.
func (s *Service) ResendEvent(ctx context.Context, id string) (ResentEvent, error) {
	disabled, err := s.q.GetEndpointDisabled(ctx, s.endpointID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ResentEvent{}, errEndpointNotFound
	}
	if err != nil {
		return ResentEvent{}, fmt.Errorf("read endpoint: %w", err)
	}
	if disabled {
		return ResentEvent{}, errEndpointDisabled
	}
	row, err := s.q.ResendEvent(ctx, fpdb.ResendEventParams{ID: id, EndpointID: s.endpointID, WindowMs: s.retryWindow.Milliseconds()})
	if err == nil {
		return ResentEvent{ID: row.ID, Type: row.EventType, Status: row.Status}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return ResentEvent{}, fmt.Errorf("resend event: %w", err)
	}
	if _, err := s.q.GetEventStatus(ctx, fpdb.GetEventStatusParams{ID: id, EndpointID: s.endpointID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ResentEvent{}, errEventNotFound
		}
		return ResentEvent{}, fmt.Errorf("read event: %w", err)
	}
	return ResentEvent{}, errEventPending
}

// Session is a checkout session as the API shows it.
type Session struct {
	ID          string
	Reference   string
	AmountCents int64
	Currency    string
	Status      string
	PaidAt      *time.Time
	ExpiresAt   time.Time
	CreatedAt   time.Time
	URL         string
}

func (s *Service) session(row fpdb.FakepaySession) Session {
	return Session{
		ID: row.ID, Reference: row.Reference, AmountCents: row.AmountCents, Currency: row.Currency,
		Status: row.Status, PaidAt: row.PaidAt, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt,
		URL: s.publicURL + "/sessions/" + row.ID,
	}
}

// CreateSessionInput is a merchant's request for a session.
type CreateSessionInput struct {
	Reference   string // the merchant's idempotency key (ours: pay_<random>)
	AmountCents int64
	Currency    string
	ExpiresAt   time.Time
}

// CreateSession opens a session, or returns the one the endpoint already
// has with this reference (created false): a merchant retrying gets the
// same session. The existing session is looked up first (second review),
// so a retry is answered whatever its expiry says, even once the first
// one has passed; the same reference with another amount or currency is
// 409 idempotency_conflict, another expiry is ignored (the first one
// stands). Only a new session's expiry is checked: in the future, at most
// 24 hours ahead (400).
func (s *Service) CreateSession(ctx context.Context, in CreateSessionInput) (session Session, created bool, err error) {
	if existing, found, err := s.byReference(ctx, in); found || err != nil {
		return existing, false, err
	}
	if now := s.now(); !in.ExpiresAt.After(now) || in.ExpiresAt.After(now.Add(maxSessionLifetime)) {
		return Session{}, false, apperr.InvalidFields(map[string]string{"expires_at": "must be in the future, at most 24 hours ahead"})
	}
	row, err := s.q.CreateSession(ctx, fpdb.CreateSessionParams{
		ID: newID("cs_"), EndpointID: s.endpointID, Reference: in.Reference,
		AmountCents: in.AmountCents, Currency: in.Currency, ExpiresAt: in.ExpiresAt,
	})
	if err == nil {
		return s.session(row), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Session{}, false, fmt.Errorf("create session: %w", err)
	}
	// Another request with this reference created it in between.
	existing, found, err := s.byReference(ctx, in)
	if err == nil && !found {
		err = errors.New("create session: the reference's session vanished")
	}
	return existing, false, err
}

// byReference returns the endpoint's session with in's reference, if any:
// 409 idempotency_conflict when its amount or currency differ from in's.
func (s *Service) byReference(ctx context.Context, in CreateSessionInput) (Session, bool, error) {
	row, err := s.q.GetSessionByReference(ctx, fpdb.GetSessionByReferenceParams{EndpointID: s.endpointID, Reference: in.Reference})
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, false, nil
	}
	if err != nil {
		return Session{}, false, fmt.Errorf("read session by reference: %w", err)
	}
	if row.AmountCents != in.AmountCents || row.Currency != in.Currency {
		return Session{}, true, errIdempotencyConflict
	}
	return s.session(row), true, nil
}

// GetSession returns a session, or 404 session_not_found.
func (s *Service) GetSession(ctx context.Context, id string) (Session, error) {
	row, err := s.q.GetSession(ctx, fpdb.GetSessionParams{EndpointID: s.endpointID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, errSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("read session: %w", err)
	}
	return s.session(row), nil
}

// Knobs are the test knobs of complete (decided 2026-12-14), applied to
// the event it sends. Normal delivery (no knobs) is immediate and in order.
type Knobs struct {
	WebhookDelay time.Duration // the event is due this much later
	SendTwice    bool          // the same event (same ID) delivered twice
	FailFirst    int           // the first n attempts (at most 5) fail without being sent
	// HoldBack keeps the event until a later event of its session has been
	// delivered, at most this long, then it is sent anyway (events out of
	// order; nothing stays held forever).
	HoldBack time.Duration
}

// CompleteSession is the fan paying (outcome succeeded: status paid,
// paid_at now, payment.succeeded) or the card being declined (declined,
// payment.failed). Only an open session not past its expiry (by Postgres's
// clock) can be completed: else 409 session_not_open or 410
// session_expired (the expiry job will end it and send payment.expired).
func (s *Service) CompleteSession(ctx context.Context, id, outcome string, knobs Knobs) (Session, error) {
	var status, event string
	switch outcome {
	case OutcomeSucceeded:
		status, event = StatusPaid, EventSucceeded
	case OutcomeDeclined:
		status, event = StatusDeclined, EventFailed
	default:
		return Session{}, apperr.InvalidFields(map[string]string{"outcome": "must be succeeded or declined"})
	}
	var done Session
	err := database.WithTx(ctx, s.conn, func(tx pgx.Tx) error {
		q := fpdb.New(tx)
		locked, err := q.LockSession(ctx, fpdb.LockSessionParams{EndpointID: s.endpointID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return errSessionNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case locked.FakepaySession.Status == StatusExpired:
			return errSessionExpired
		case locked.FakepaySession.Status != StatusOpen:
			return errSessionNotOpen
		case !locked.Now.Before(locked.FakepaySession.ExpiresAt):
			return errSessionExpired
		}
		done, err = s.changeStatus(ctx, q, id, status, event, knobs)
		return err
	})
	if err != nil {
		return Session{}, fmt.Errorf("complete session: %w", err)
	}
	return done, nil
}

// RefundSession refunds a paid session: status refunded,
// payment.refunded. Refunding it again returns it unchanged and sends
// nothing (a merchant retrying); any other status is 409 session_not_paid.
func (s *Service) RefundSession(ctx context.Context, id string) (Session, error) {
	var done Session
	err := database.WithTx(ctx, s.conn, func(tx pgx.Tx) error {
		q := fpdb.New(tx)
		locked, err := q.LockSession(ctx, fpdb.LockSessionParams{EndpointID: s.endpointID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return errSessionNotFound
		}
		if err != nil {
			return err
		}
		switch locked.FakepaySession.Status {
		case StatusRefunded:
			done = s.session(locked.FakepaySession)
			return nil
		case StatusPaid:
		default:
			return errSessionNotPaid
		}
		done, err = s.changeStatus(ctx, q, id, StatusRefunded, EventRefunded, Knobs{})
		return err
	})
	if err != nil {
		return Session{}, fmt.Errorf("refund session: %w", err)
	}
	return done, nil
}

// ExpireDue ends every open session of the endpoint past its expiry (status expired,
// payment.expired), in batches of expireBatchSize, each batch one
// transaction; a session being completed right now is skipped (locked) and
// decided by its completion. Returns how many it ended.
func (s *Service) ExpireDue(ctx context.Context) (int, error) {
	total := 0
	for {
		n := 0
		err := database.WithTx(ctx, s.conn, func(tx pgx.Tx) error {
			q := fpdb.New(tx)
			ids, err := q.ListSessionsToExpire(ctx, fpdb.ListSessionsToExpireParams{EndpointID: s.endpointID, BatchSize: s.expireBatch})
			if err != nil {
				return err
			}
			for _, id := range ids {
				if _, err := s.changeStatus(ctx, q, id, StatusExpired, EventExpired, Knobs{}); err != nil {
					return err
				}
			}
			n = len(ids)
			return nil
		})
		if err != nil {
			return total, fmt.Errorf("expire sessions (%d expired before): %w", total, err)
		}
		total += n
		if n < int(s.expireBatch) {
			return total, nil
		}
	}
}

// changeStatus sets a locked session's status and queues the event that
// reports it, in the caller's transaction.
func (s *Service) changeStatus(ctx context.Context, q *fpdb.Queries, id, status, eventType string, knobs Knobs) (Session, error) {
	row, err := q.SetSessionStatus(ctx, fpdb.SetSessionStatusParams{EndpointID: s.endpointID, ID: id, Status: status})
	if err != nil {
		return Session{}, err
	}
	session := s.session(fpdb.FakepaySession{
		ID: row.ID, EndpointID: row.EndpointID, Reference: row.Reference, AmountCents: row.AmountCents,
		Currency: row.Currency, Status: row.Status, PaidAt: row.PaidAt, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt,
	})
	eventID := newID("evt_")
	body := Event{ID: eventID, Type: eventType, Created: row.EventAt.UTC(), Data: EventData{
		Reference: row.Reference, SessionID: row.ID, AmountCents: row.AmountCents, Currency: row.Currency,
	}}
	if eventType == EventSucceeded && row.PaidAt != nil {
		paid := row.PaidAt.UTC()
		body.Data.PaidAt = &paid // only on payment.succeeded (decided 2026-12-14)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Session{}, fmt.Errorf("encode event: %w", err)
	}
	copies := int32(1)
	if knobs.SendTwice {
		copies = 2
	}
	sessionID := row.ID
	if err := q.InsertOutbox(ctx, fpdb.InsertOutboxParams{
		ID: eventID, EndpointID: row.EndpointID, EventType: eventType, Payload: payload, SessionID: &sessionID,
		DelayMs: knobs.WebhookDelay.Milliseconds(), Copies: copies, FailFirst: int32(knobs.FailFirst),
		HoldMs: knobs.HoldBack.Milliseconds(), WindowMs: s.retryWindow.Milliseconds(),
	}); err != nil {
		return Session{}, fmt.Errorf("queue event: %w", err)
	}
	return session, nil
}

// Event is a webhook's body (decided 2026-12-14, (h)): {"id", "type",
// "created", "data": {...}}. The ID is the same on every delivery of it.
type Event struct {
	ID      string    `json:"id"`
	Type    string    `json:"type"`
	Created time.Time `json:"created"`
	Data    EventData `json:"data"`
}

// EventData is what an event is about. PaidAt is present only on
// payment.succeeded.
type EventData struct {
	Reference   string     `json:"reference"`
	SessionID   string     `json:"session_id"`
	AmountCents int64      `json:"amount_cents"`
	Currency    string     `json:"currency"`
	PaidAt      *time.Time `json:"paid_at,omitempty"`
}

// idEncoding writes IDs in lower-case base32 without padding.
var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newID returns prefix and 16 random bytes (128 bits): "cs_…", "evt_…".
func newID(prefix string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand, Go 1.24+)
	return prefix + strings.ToLower(idEncoding.EncodeToString(b))
}

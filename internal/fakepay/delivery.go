package fakepay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	fpdb "github.com/bigmohyy/ticketsmaster-clone/internal/fakepay/db"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/database"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/jobs"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/webhooksig"
)

const (
	// leaseMargin is added to the delivery timeout to lease a claimed
	// event: a worker that dies mid-send leaves it due again that much
	// later.
	leaseMargin = 30 * time.Second
	// recordTimeout bounds recording an attempt. It runs without the run's
	// cancellation (an answered send is recorded even during the
	// shutdown), so it needs a deadline of its own.
	recordTimeout = 5 * time.Second
	// runMargin is a delivery run's time beyond one send's timeout: a run
	// claims only while a whole send still fits, and records after it.
	runMargin = 5 * time.Second
	// backlogWait is the wait before the next run after a run that ended
	// on its own deadline with events still due.
	backlogWait = 10 * time.Millisecond
	// maxResponseBody is how much of the merchant's answer is kept (2 KB).
	maxResponseBody = 2 << 10
)

// DeliveryPolicy is how events are sent and retried (decided 2026-12-14,
// (e); a time cutoff since the first review): an event is retried for
// RetryWindow from when it was first due, waiting RetryBase after the first
// failure and doubling, each wait at most RetryMax, jitter shortening
// it by up to 20% (never lengthening it: polish round), then exhausted; each attempt takes at most Timeout. The endpoint is disabled
// at the first failed delivery more than DisableAfter after the first
// failure since its last success (second review: measured time, not a
// count; DisableAfter is at most RetryWindow − RetryMax, and no wait is
// longer than RetryMax, so a failing event always gets there before its
// window ends), and enabled again only by hand (POST /endpoint/enable, or a
// restart).
type DeliveryPolicy struct {
	RetryWindow  time.Duration
	RetryBase    time.Duration
	RetryMax     time.Duration
	Timeout      time.Duration
	DisableAfter time.Duration
}

// Deliverer sends the endpoint's due events (the outbox's delivery
// worker).
type Deliverer struct {
	conn       Conn
	q          *fpdb.Queries
	endpointID int64
	client     *http.Client
	policy     DeliveryPolicy
	now        func() time.Time // the signature's time
	jitter     func() float64   // in [0, 1)
	// afterSend, nil in production, runs after each send returns, before
	// its outcome is judged: tests stop the run there.
	afterSend func()
}

// NewDeliverer returns a delivery worker for the endpoint endpointID, on
// conn. It follows no redirect: a 3xx counts as a failure, as with real
// providers.
func NewDeliverer(conn Conn, endpointID int64, policy DeliveryPolicy) *Deliverer {
	return &Deliverer{
		conn:       conn,
		q:          fpdb.New(conn),
		endpointID: endpointID,
		client:     &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		policy:     policy,
		now:        time.Now,
		jitter:     rand.Float64,
	}
}

// WithTransport sends the webhooks through rt (step 3c: a
// tracing.Transport) and returns d. Call it before the first delivery.
func (d *Deliverer) WithTransport(rt http.RoundTripper) *Deliverer {
	d.client.Transport = rt
	return d
}

// RunTimeout is one delivery run's deadline: a send's timeout plus a
// margin, so a run always has time for at least one whole send and its
// record.
func (d *Deliverer) RunTimeout() time.Duration { return d.policy.Timeout + runMargin }

// RunDelivery runs the delivery job until ctx is cancelled (the shutdown):
// a run at once, then after poll, or after backlogWait when a run ended on
// its own deadline with events still due. Each run has RunTimeout (the
// review's C1: a deadline of one poll interval, 500 ms, cut every slower
// send off unrecorded, so it was sent again and again).
func RunDelivery(ctx context.Context, d *Deliverer, poll time.Duration) {
	schedule := jobs.Schedule{MinWait: min(backlogWait, poll), MaxWait: poll, Timeout: d.RunTimeout()}
	jobs.RunScheduled(ctx, "deliver", schedule, func(ctx context.Context) (time.Duration, error) {
		result, err := d.DeliverDue(ctx)
		if result.Delivered+result.Retrying+result.Exhausted > 0 {
			slog.InfoContext(ctx, "webhook events sent", "job", "deliver",
				"delivered", result.Delivered, "retrying", result.Retrying, "exhausted", result.Exhausted)
		}
		if errors.Is(err, context.Canceled) {
			return poll, nil // the shutdown
		}
		if result.More {
			return backlogWait, err
		}
		return poll, err
	})
}

// DeliveryResult is what one run did.
type DeliveryResult struct {
	Delivered int  // events delivered (every copy)
	Retrying  int  // attempts that failed, the event due again later
	Exhausted int  // events past their retry window, never sent again
	More      bool // the run ended on its own deadline: events may still be due
}

// DeliverDue first exhausts the endpoint's events stuck past their retry
// window, then sends every due event once (each its next attempt), oldest
// first, until none is due, ctx is cancelled (the shutdown: returns
// context.Canceled), or ctx's deadline leaves less than one send's timeout
// (it then stops claiming and returns nil, More set: the run's deadline
// never cuts a send it claimed).
//
// An event is claimed with a lease (ClaimDueEvent: FOR UPDATE SKIP LOCKED,
// its next attempt pushed past the send's timeout, committed), so the send
// runs outside any transaction and several workers never send the same
// event at once; its outcome is then recorded in one transaction.
func (d *Deliverer) DeliverDue(ctx context.Context) (DeliveryResult, error) {
	var result DeliveryResult
	overdue, err := d.q.ExhaustOverdueEvents(ctx, d.endpointID)
	if err != nil {
		return result, runEnded(ctx, &result, fmt.Errorf("exhaust overdue events: %w", err))
	}
	for _, ev := range overdue {
		result.Exhausted++
		slog.WarnContext(ctx, "webhook event exhausted: its retry window ended without a recorded attempt",
			"event_id", ev.ID, "event_type", ev.EventType, "attempts", ev.Attempts)
	}
	lease := (d.policy.Timeout + leaseMargin).Milliseconds()
	for {
		if err := ctx.Err(); err != nil {
			return result, runEnded(ctx, &result, err)
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d.policy.Timeout {
			result.More = true // no time for a whole send: the next run goes on
			return result, nil
		}
		ev, err := d.q.ClaimDueEvent(ctx, fpdb.ClaimDueEventParams{LeaseMs: lease, EndpointID: d.endpointID})
		if errors.Is(err, pgx.ErrNoRows) {
			return result, nil
		}
		if err != nil {
			return result, runEnded(ctx, &result, fmt.Errorf("claim a due event: %w", err))
		}
		if err := d.attempt(ctx, ev, &result); err != nil {
			return result, err // the shutdown, or a failed record (its own deadline): never the run's
		}
	}
}

// runEnded is DeliverDue's error for err: the run's own deadline as nil (a
// backlog, More set: not a job error); anything else, the shutdown's
// cancellation included, as is.
func runEnded(ctx context.Context, result *DeliveryResult, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		result.More = true
		return nil
	}
	return err
}

// attempt makes one delivery attempt of ev and records it.
func (d *Deliverer) attempt(ctx context.Context, ev fpdb.ClaimDueEventRow, result *DeliveryResult) error {
	retry := d.backoff(int(ev.Attempts) + 1)
	// The fail_first_deliveries knob: nothing is sent, and the endpoint
	// isn't blamed (it would be disabled by a test's own knob). Only while
	// the retry after it still falls inside the window (second review): a
	// simulated failure whose retry would land at or after the window's end
	// sends for real instead, so the knob always ends in a real send,
	// whatever the settings.
	if ev.Attempts < ev.FailFirst && ev.ClaimedAt.Add(retry).Before(ev.DeliverUntil) {
		msg := "simulated failure (fail_first_deliveries)"
		return d.record(ctx, ev, outcome{err: &msg}, retry, false, result)
	}
	secret, err := webhooksig.DecodeSecret(ev.Secret)
	if err != nil {
		return fmt.Errorf("endpoint %d: the webhook secret %w", ev.EndpointID, err)
	}
	out := d.send(ctx, ev, secret)
	if d.afterSend != nil {
		d.afterSend()
	}
	if out.status == nil && errors.Is(ctx.Err(), context.Canceled) {
		// Cut off by the shutdown (only the parent's cancellation counts):
		// not the merchant's failure, and no attempt to record. The claim
		// is given back (second review), so after a restart the event is
		// simply due again, not exhausted unsent as an unrecorded claim. A
		// send that ran out of time (its own timeout, or the run's
		// deadline) is a failed attempt, recorded.
		d.releaseClaim(ctx, ev)
		return ctx.Err()
	}
	// A send the merchant answered is recorded even if the shutdown came
	// meanwhile, so a delivered event isn't sent again.
	return d.record(ctx, ev, out, retry, true, result)
}

// releaseClaim gives ev's claim back (ReleaseClaim), without ctx's
// cancellation, within recordTimeout. A failure is only logged: the lease
// then makes the event due again anyway.
func (d *Deliverer) releaseClaim(ctx context.Context, ev fpdb.ClaimDueEventRow) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if err := d.q.ReleaseClaim(ctx, fpdb.ReleaseClaimParams{ID: ev.ID, ClaimedAt: ev.ClaimedAt}); err != nil {
		slog.WarnContext(ctx, "release a webhook event's claim after the shutdown cut its send; its lease makes it due again",
			"event_id", ev.ID, "error", err)
	}
}

// outcome is one send's result.
type outcome struct {
	status   *int32
	err      *string
	body     *string
	duration *int32
}

func (o outcome) ok() bool { return o.status != nil && *o.status >= 200 && *o.status < 300 }

// send POSTs the event, signed now (a fresh timestamp on every attempt, the
// same event ID), with the policy's timeout.
func (d *Deliverer) send(ctx context.Context, ev fpdb.ClaimDueEventRow, secret []byte) outcome {
	body := []byte(ev.Payload)
	ctx, cancel := context.WithTimeout(ctx, d.policy.Timeout)
	defer cancel()
	start := time.Now()
	elapsed := func() *int32 { ms := int32(time.Since(start).Milliseconds()); return &ms }

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ev.Url, bytes.NewReader(body))
	if err != nil {
		msg := "build request: " + err.Error()
		return outcome{err: &msg, duration: elapsed()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "fakepay/1")
	req.Header.Set(webhooksig.Header, webhooksig.Sign(secret, d.now(), body))
	resp, err := d.client.Do(req)
	if err != nil {
		msg := err.Error()
		return outcome{err: &msg, duration: elapsed()}
	}
	defer func() { _ = resp.Body.Close() }()
	kept, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	status, text := int32(resp.StatusCode), storableText(kept)
	return outcome{status: &status, body: &text, duration: elapsed()}
}

// storableText turns the first bytes of a merchant's answer (at most
// maxResponseBody, maybe cut there) into text Postgres accepts: a
// character cut by the limit dropped, invalid UTF-8 (a gzip body, say)
// replaced with U+FFFD, NUL bytes removed, and the result again at most
// maxResponseBody bytes, cut between characters.
func storableText(b []byte) string {
	if len(b) == maxResponseBody {
		for i := 1; i <= utf8.UTFMax && i <= len(b); i++ {
			if utf8.RuneStart(b[len(b)-i]) {
				if !utf8.FullRune(b[len(b)-i:]) {
					b = b[:len(b)-i]
				}
				break
			}
		}
	}
	s := strings.ReplaceAll(strings.ToValidUTF8(string(b), "�"), "\x00", "")
	if len(s) > maxResponseBody {
		cut := maxResponseBody
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

// record stores the attempt and its consequences in one transaction: the
// delivery row; the event delivered (every copy sent) or due again after
// retry, or exhausted past its window; the endpoint's failure run (blame
// false: a simulated failure doesn't count) or its success; and, after a
// delivery, the session's held-back events released. The event changes
// only while still pending under this claim (a worker stalled past its
// lease changes nothing; a 2xx still counts as the endpoint's success).
// result counts it only once the transaction committed. It runs without
// ctx's cancellation, within recordTimeout.
func (d *Deliverer) record(ctx context.Context, ev fpdb.ClaimDueEventRow, out outcome, retry time.Duration, blame bool, result *DeliveryResult) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	var status string      // the event's new status; "" when it wasn't ours to change
	var newlyDisabled bool // this failure disabled the endpoint
	err := database.WithTx(ctx, d.conn, func(tx pgx.Tx) error {
		status, newlyDisabled = "", false // a retried transaction starts over
		q := fpdb.New(tx)
		if err := q.RecordDelivery(ctx, fpdb.RecordDeliveryParams{
			OutboxID: ev.ID, StatusCode: out.status, Error: out.err, ResponseBody: out.body, DurationMs: out.duration,
		}); err != nil {
			return err
		}
		if out.ok() {
			var err error
			status, err = q.EventDelivered(ctx, fpdb.EventDeliveredParams{ID: ev.ID, ClaimedAt: ev.ClaimedAt})
			if errors.Is(err, pgx.ErrNoRows) {
				status = "" // settled or reclaimed meanwhile; the endpoint did answer 2xx
			} else if err != nil {
				return err
			}
			if err := q.EndpointSucceeded(ctx, ev.EndpointID); err != nil {
				return err
			}
			if status != "" && ev.SessionID != nil {
				if _, err := q.ReleaseHeldBack(ctx, fpdb.ReleaseHeldBackParams{SessionID: ev.SessionID, DeliveredID: ev.ID}); err != nil {
					return err
				}
			}
			return nil
		}
		var err error
		status, err = q.EventFailed(ctx, fpdb.EventFailedParams{ID: ev.ID, RetryMs: retry.Milliseconds(), ClaimedAt: ev.ClaimedAt})
		if errors.Is(err, pgx.ErrNoRows) {
			status = ""
			return nil
		}
		if err != nil {
			return err
		}
		if !blame {
			return nil
		}
		newlyDisabled, err = q.EndpointFailed(ctx, fpdb.EndpointFailedParams{EndpointID: ev.EndpointID, DisableAfterMs: d.policy.DisableAfter.Milliseconds()})
		return err
	})
	if err != nil {
		return fmt.Errorf("record delivery of %s: %w", ev.ID, err)
	}
	switch status {
	case "delivered":
		result.Delivered++
	case "exhausted":
		result.Exhausted++
		slog.WarnContext(ctx, "webhook event exhausted: its retry window ended", "event_id", ev.ID,
			"event_type", ev.EventType, "attempts", ev.Attempts+1, "retry_window", d.policy.RetryWindow.String())
	case "pending":
		if !out.ok() {
			result.Retrying++
		}
	}
	if newlyDisabled {
		slog.WarnContext(ctx, "webhook endpoint disabled: every delivery failed for longer than FAKEPAY_DISABLE_AFTER; POST /endpoint/enable (or a restart) enables it",
			"endpoint_id", ev.EndpointID, "disable_after", d.policy.DisableAfter.String())
	}
	return nil
}

// backoff is the wait after the attempt-th failed attempt: RetryBase
// doubled attempt-1 times, at most RetryMax, then jitter that only
// shortens it: a random wait in (0.8 × wait, wait], so no wait is ever
// longer than RetryMax, which LoadConfig's bound on DisableAfter relies on.
func (d *Deliverer) backoff(attempt int) time.Duration {
	wait := d.policy.RetryBase
	for i := 1; i < attempt && wait < d.policy.RetryMax; i++ {
		wait *= 2
	}
	wait = min(wait, d.policy.RetryMax)
	return time.Duration(float64(wait) * (1 - 0.2*d.jitter()))
}

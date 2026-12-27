package checkout

// Recorder receives what checkout did that only its services see, for the
// API's metrics (Phase 2 step 3b, decided 2026-12-27: checkout declares
// the interface, the API wires a Prometheus one, so the services never
// import a metrics library). What HTTP shows (holds and payments created
// or refused, by error code) is counted by the HTTP middleware instead.
//
// Every value it gets is from a fixed set (an event type, a result, a
// reason), never an ID. OrderCreated and RefundOwed are called only after
// the commit, so a rolled-back transaction creates no order and owes no
// refund in the metrics; WebhookEvent is called once per event handled,
// whatever happened, a rolled-back one included (as "error"). The methods
// must be fast and safe for concurrent use.
type Recorder interface {
	// WebhookEvent: a provider event was handled. eventType is one of the
	// four known types, or "unknown"; result is an EventResult, or "error"
	// when handling it failed (the provider sends it again).
	WebhookEvent(eventType string, result string)
	// OrderCreated: a payment became an order, of tickets tickets (after
	// the commit).
	OrderCreated(tickets int)
	// RefundOwed: a payment's money is owed back, for reason, one of
	// RefundReasons (after the commit).
	RefundOwed(reason string)
}

// RefundReasons lists every reason RefundOwed can be given, so a Recorder
// can create each at zero.
func RefundReasons() []string {
	return []string{refundAmountMismatch, refundHoldEnded, refundPaidLate, refundEventCancelled,
		refundAlreadyFailed, refundTicketsChanged, refundInvalidEvent}
}

// noRecorder records nothing: the Recorder until WithRecorder sets one.
type noRecorder struct{}

// WebhookEvent records nothing.
func (noRecorder) WebhookEvent(string, string) {}

// OrderCreated records nothing.
func (noRecorder) OrderCreated(int) {}

// RefundOwed records nothing.
func (noRecorder) RefundOwed(string) {}

// webhookError is the result WebhookEvent gets when handling failed.
const webhookError = "error"

// WithRecorder sets where the payments service reports what it did (nil:
// nowhere). It returns p.
func (p *Payments) WithRecorder(r Recorder) *Payments {
	if r == nil {
		r = noRecorder{}
	}
	p.recorder = r
	return p
}

// eventTypeLabel is ev's type for a Recorder: one of the four known types,
// or "unknown" (a provider's new type, any length: never a label).
func eventTypeLabel(t string) string {
	if knownEventType(t) {
		return t
	}
	return "unknown"
}

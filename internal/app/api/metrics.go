package api

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
)

// checkoutMetrics is the Prometheus checkout.Recorder (Phase 2 step 3b):
// what the payment webhook did, counted per API instance.
type checkoutMetrics struct {
	events  *prometheus.CounterVec // payment_webhook_events_total{type,result}
	orders  prometheus.Counter     // orders_created_total
	tickets prometheus.Counter     // tickets_sold_total
	refunds *prometheus.CounterVec // refunds_owed_total{reason}
}

// newCheckoutMetrics registers checkout's metrics in reg, every webhook
// type and result and every refund reason created at zero (a rate works
// from the first scrape, and the family is there before any refund).
func newCheckoutMetrics(reg prometheus.Registerer) *checkoutMetrics {
	m := &checkoutMetrics{
		events: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "payment_webhook_events_total",
			Help: "Payment provider events the webhook handled, by type (unknown for a type we don't know) and result (processed, duplicate, ignored, parked, error).",
		}, []string{"type", "result"}),
		orders: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "orders_created_total",
			Help: "Orders created from successful payments.",
		}),
		tickets: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tickets_sold_total",
			Help: "Tickets sold in those orders.",
		}),
		refunds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "refunds_owed_total",
			Help: "Successful payments that couldn't become an order, so their money is owed back, by reason (every reason present from the start); not counted when a refund the provider already sent settles it.",
		}, []string{"reason"}),
	}
	reg.MustRegister(m.events, m.orders, m.tickets, m.refunds)
	for _, typ := range []string{checkout.EventPaymentSucceeded, checkout.EventPaymentFailed,
		checkout.EventPaymentExpired, checkout.EventPaymentRefunded, "unknown"} {
		for _, result := range []checkout.EventResult{checkout.EventProcessed, checkout.EventDuplicate,
			checkout.EventIgnored, checkout.EventParked, "error"} {
			m.events.WithLabelValues(typ, string(result))
		}
	}
	for _, reason := range checkout.RefundReasons() {
		m.refunds.WithLabelValues(reason)
	}
	return m
}

// WebhookEvent counts a handled provider event.
func (m *checkoutMetrics) WebhookEvent(eventType, result string) {
	m.events.WithLabelValues(eventType, result).Inc()
}

// OrderCreated counts an order and its tickets.
func (m *checkoutMetrics) OrderCreated(tickets int) {
	m.orders.Inc()
	m.tickets.Add(float64(tickets))
}

// RefundOwed counts a payment whose money is owed back.
func (m *checkoutMetrics) RefundOwed(reason string) {
	m.refunds.WithLabelValues(reason).Inc()
}

package api

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bigmohyy/ticketsmaster-clone/internal/checkout"
)

// counter returns the value of the counter name with exactly these label
// values in reg, and the number of series name has.
func counter(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) (value float64, series int) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			series++
			have := map[string]string{}
			for _, l := range m.GetLabel() {
				have[l.GetName()] = l.GetValue()
			}
			match := len(have) == len(labels)
			for k, v := range labels {
				match = match && have[k] == v
			}
			if match {
				value = m.GetCounter().GetValue()
			}
		}
	}
	return value, series
}

// The Prometheus recorder counts what checkout reports, every webhook
// type and result and every refund reason present at zero from the start.
func TestCheckoutMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := newCheckoutMetrics(reg)
	if _, n := counter(t, reg, "payment_webhook_events_total", nil); n != 25 {
		t.Errorf("webhook series at the start: %d, want 25 (5 types × 5 results)", n)
	}
	if _, n := counter(t, reg, "refunds_owed_total", nil); n != len(checkout.RefundReasons()) {
		t.Errorf("refund series at the start: %d, want one per reason (%d)", n, len(checkout.RefundReasons()))
	}
	m.WebhookEvent("payment.succeeded", "processed")
	m.WebhookEvent("payment.succeeded", "processed")
	m.OrderCreated(3)
	m.RefundOwed("hold_ended")

	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"payment_webhook_events_total", map[string]string{"type": "payment.succeeded", "result": "processed"}, 2},
		{"payment_webhook_events_total", map[string]string{"type": "unknown", "result": "error"}, 0},
		{"orders_created_total", map[string]string{}, 1},
		{"tickets_sold_total", map[string]string{}, 3},
		{"refunds_owed_total", map[string]string{"reason": "hold_ended"}, 1},
	} {
		if got, _ := counter(t, reg, c.name, c.labels); got != c.want {
			t.Errorf("%s%v = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
}

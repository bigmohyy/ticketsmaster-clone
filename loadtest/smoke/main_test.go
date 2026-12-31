package main

import (
	"strings"
	"testing"
)

func TestSumMetric(t *testing.T) {
	page := `# HELP payment_webhook_events_total Payment provider events the webhook handled.
# TYPE payment_webhook_events_total counter
payment_webhook_events_total{result="duplicate",type="payment.succeeded"} 7
payment_webhook_events_total{result="processed",type="payment.failed"} 1
payment_webhook_events_total{result="processed",type="payment.succeeded"} 3
payment_webhook_events_total_other{result="processed"} 100
http_requests_total{code="",method="GET",result="processed"} 50
`
	got, err := sumMetric(strings.NewReader(page), "payment_webhook_events_total", `result="processed"`)
	if err != nil {
		t.Fatal(err)
	}
	if got != 4 {
		t.Fatalf("sum = %v, want 4 (the two processed lines only)", got)
	}
}

func TestSumMetricMissing(t *testing.T) {
	if _, err := sumMetric(strings.NewReader("up 1\n"), "payment_webhook_events_total", `result="processed"`); err == nil {
		t.Fatal("sum of a missing metric = nil error, want one (a wrong metrics URL must not read as zero)")
	}
}

func TestSumMetricBadValue(t *testing.T) {
	page := `payment_webhook_events_total{result="processed"} many` + "\n"
	if _, err := sumMetric(strings.NewReader(page), "payment_webhook_events_total", `result="processed"`); err == nil {
		t.Fatal("sum of an unreadable value = nil error, want one")
	}
}

func TestErrorLines(t *testing.T) {
	logs := []byte(`lt-api-1-1  | {"time":"x","level":"WARN","msg":"slow"}
lt-worker-1  | {"time":"x","level":"ERROR","msg":"job run failed"}
lt-api-2-1  | {"time":"x","level":"INFO","msg":"an ERROR in the message is not a level"}
lt-fakepay-1  | {"time":"x","level":"ERROR","msg":"deliver"}
`)
	got := errorLines(logs)
	if len(got) != 2 || !strings.Contains(got[0], "job run failed") || !strings.Contains(got[1], "deliver") {
		t.Fatalf("errorLines = %q, want the two ERROR lines", got)
	}
	if got := errorLines([]byte("lt-api-1-1  | {\"level\":\"WARN\"}\n")); len(got) != 0 {
		t.Fatalf("errorLines of no errors = %q, want none", got)
	}
}

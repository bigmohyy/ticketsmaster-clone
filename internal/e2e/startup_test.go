package e2e_test

import (
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/e2e"
)

// Group 1: starting up. The API reports what it depends on, and refuses to
// start on settings that can't work.

// TestReadyz: the three programs start normally. Checks that /readyz
// answers 200 "ok" and lists each dependency the environment has as
// "ok" (the database always; each Redis when the environment has it), and
// that /healthz answers 200.
func TestReadyz(t *testing.T) {
	env := e2e.Start(t)
	api := env.Anonymous()
	api.Get(t, "/healthz").Expect(t, 200)

	var ready struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	api.Get(t, "/readyz").Expect(t, 200).JSON(t, &ready)
	want := map[string]string{"database": "ok", "redis": "disabled", "redis_limits": "disabled"}
	if env.CacheRedisURL != "" {
		want["redis"] = "ok"
	}
	if env.LimitsRedisURL != "" {
		want["redis_limits"] = "ok"
	}
	if ready.Status != "ok" || len(ready.Checks) != len(want) {
		t.Errorf("/readyz: %+v, want ok with checks %v", ready, want)
	}
	for name, status := range want {
		if ready.Checks[name] != status {
			t.Errorf("/readyz check %q is %q, want %q", name, ready.Checks[name], status)
		}
	}
}

// TestBadSettingsReportedTogether: the API is started with four broken
// settings at once. Checks that it refuses to start and that its one
// error names every one of them, so they can be fixed in one go.
func TestBadSettingsReportedTogether(t *testing.T) {
	err := e2e.StartAPIErr(t, e2e.Settings{
		"PORT":              "not-a-port",
		"RATE_LIMIT_GLOBAL": "lots",
		"HOLD_DURATION":     "5s",
		"LOG_LEVEL":         "chatty",
	})
	msg := err.Error()
	for _, name := range []string{"PORT", "RATE_LIMIT_GLOBAL", "HOLD_DURATION", "LOG_LEVEL"} {
		if !strings.Contains(msg, name) {
			t.Errorf("the error doesn't name %s:\n%s", name, msg)
		}
	}
}

// TestProductionNeedsLoginChallenge: the API is started with ENV=production
// and otherwise valid production settings (an https provider URL).
// Checks that it refuses to start because there is no login challenge
// provider yet (Turnstile isn't built).
func TestProductionNeedsLoginChallenge(t *testing.T) {
	err := e2e.StartAPIErr(t, e2e.Settings{
		"ENV":                  "production",
		"PAYMENT_PROVIDER_URL": "https://127.0.0.1:9",
	})
	if !strings.Contains(err.Error(), "login challenge") {
		t.Errorf("error %q, want it to name the missing login challenge provider", err)
	}
}

// TestSameRedisUnderTwoNames: the API is started with the rate limit Redis
// pointing at the cache Redis under another name for the same machine
// (localhost and 127.0.0.1). The settings look different, so config
// accepts them. Checks that the API still refuses to start, by asking both
// servers who they are (the same run_id).
func TestSameRedisUnderTwoNames(t *testing.T) {
	base := os.Getenv("REDIS_URL")
	if base == "" {
		t.Skip("REDIS_URL not set")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	switch u.Hostname() {
	case "localhost":
		u.Host = strings.Replace(u.Host, "localhost", "127.0.0.1", 1)
	case "127.0.0.1":
		u.Host = strings.Replace(u.Host, "127.0.0.1", "localhost", 1)
	default:
		t.Skipf("REDIS_URL's host is %q: no second name for it", u.Hostname())
	}
	// Only the identity check runs on it (INFO server) before the refusal.
	err = e2e.StartAPIErr(t, e2e.Settings{"RATE_LIMIT_REDIS_URL": u.String()})
	if !strings.Contains(err.Error(), "same Redis server") {
		t.Errorf("error %q, want the same-server refusal", err)
	}
}

// TestMetricsAddressIsTheSetting: each program is started alone without
// the harness's metrics socket, its metrics address set to 192.0.2.1 (a
// documentation address no machine has). Checks that each refuses to
// start because it can't listen there: each program opens its metrics
// socket on the address its settings give (METRICS_ADDR, and
// FAKEPAY_METRICS_ADDR for fakepay), not on a fixed one (3d's fixes,
// item 7).
func TestMetricsAddressIsTheSetting(t *testing.T) {
	for program, key := range map[string]string{
		"api":     "METRICS_ADDR",
		"worker":  "METRICS_ADDR",
		"fakepay": "FAKEPAY_METRICS_ADDR",
	} {
		t.Run(program, func(t *testing.T) {
			err := e2e.StartOwnMetricsErr(t, program, e2e.Settings{key: "192.0.2.1"})
			if msg := err.Error(); !strings.Contains(msg, "listen for metrics") || !strings.Contains(msg, "192.0.2.1") {
				t.Errorf("%s: error %q, want it to fail listening for metrics on 192.0.2.1", program, msg)
			}
		})
	}
}

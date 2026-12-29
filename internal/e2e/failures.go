package e2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// The helpers of group 7, failure modes (docs/api-design.md 7.4, F1-F3):
// break a link, restart one program, kill one program's database
// connections, hold a row lock, read /readyz, enable fakepay's webhook
// endpoint and resend an event.

// view returns a listener for one run of the program, or nil without a
// socket (the worker has no public one; startAloneErr may give no metrics
// socket): an interface holding a nil *sharedListener would not be nil.
func (s *sharedListener) view() net.Listener {
	if s == nil {
		return nil
	}
	return s.attach()
}

// startLinks puts a Link on each connection and points the settings at
// them (WithLinks). The cache and limits links exist only when their Redis
// is configured. Called after fillSettings, so an override's URL is the
// one proxied.
func (env *Env) startLinks(t *testing.T, apiAddr, fakepayAddr string) {
	t.Helper()
	env.links = map[string]*Link{}
	s := env.settings
	proxy := func(name, key string) {
		target, err := hostPort(s[key])
		if err != nil {
			t.Fatalf("link %s: %s: %v", name, key, err)
		}
		l := newLink(t, name, target)
		if s[key], err = viaLink(s[key], l); err != nil {
			t.Fatalf("link %s: %v", name, err)
		}
		env.links[name] = l
	}
	// fakepay keeps a direct connection to its own data.
	if s["FAKEPAY_DATABASE_URL"] == "" {
		s["FAKEPAY_DATABASE_URL"] = s["DATABASE_URL"]
	}
	proxy(LinkPostgres, "DATABASE_URL")
	if s["REDIS_URL"] != "" {
		proxy(LinkCacheRedis, "REDIS_URL")
	}
	if s["RATE_LIMIT_REDIS_URL"] != "" {
		proxy(LinkLimitsRedis, "RATE_LIMIT_REDIS_URL")
	}
	provider := newLink(t, LinkProvider, fakepayAddr)
	s["PAYMENT_PROVIDER_URL"] = "http://" + provider.Addr()
	env.links[LinkProvider] = provider
	webhook := newLink(t, LinkWebhook, apiAddr)
	s["FAKEPAY_WEBHOOK_URL"] = "http://" + webhook.Addr() + WebhookPath
	env.links[LinkWebhook] = webhook
}

// Link returns the named link (LinkPostgres, LinkCacheRedis,
// LinkLimitsRedis, LinkProvider, LinkWebhook). The test must have started
// WithLinks; it is skipped when the link's Redis isn't configured
// (REDIS_URL or RATE_LIMIT_REDIS_URL unset), as Redis tests are.
func (env *Env) Link(t testing.TB, name string) *Link {
	t.Helper()
	if env.links == nil {
		t.Fatalf("no links: start the environment with e2e.WithLinks()")
	}
	l := env.links[name]
	switch {
	case l != nil:
		return l
	case name == LinkCacheRedis:
		t.Skip("REDIS_URL not set: no cache Redis to cut")
	case name == LinkLimitsRedis:
		t.Skip("RATE_LIMIT_REDIS_URL not set: no limits Redis to cut")
	default:
		t.Fatalf("no link %q", name)
	}
	return nil
}

// StopProgram stops one program ("api", "worker" or "fakepay") as a stop
// signal would, waits for it, and returns its Run's result for the test
// to judge (the cleanup won't). Its sockets stay open: while it is
// stopped, a connection to it is closed at once, as a stopped server's
// port refuses it. The other programs keep running.
func (env *Env) StopProgram(t testing.TB, name string) error {
	t.Helper()
	p := env.program(t, name)
	select {
	case <-p.finished:
		t.Fatalf("%s isn't running", name)
	default:
	}
	p.ln.keep() // its sockets stay open for StartProgram
	p.metricsLn.keep()
	p.cancel()
	select {
	case <-p.finished:
	case <-time.After(stopTimeout):
		t.Fatalf("%s didn't stop within %s", name, stopTimeout)
	}
	env.mu.Lock()
	p.stoppedByTest = true
	env.mu.Unlock()
	return p.err
}

// StartProgram starts a program StopProgram stopped, with the same
// settings and on the same sockets (its URLs don't change), and waits
// until it is ready. The cleanup judges this new run as it does the
// others.
func (env *Env) StartProgram(t testing.TB, name string) {
	t.Helper()
	p := env.program(t, name)
	select {
	case <-p.finished:
	default:
		t.Fatalf("%s is still running: StopProgram first", name)
	}
	if err := env.startProgram(name, p.run, p.ln, p.metricsLn); err != nil {
		t.Fatal(err)
	}
}

// program returns the latest run of the named program.
func (env *Env) program(t testing.TB, name string) *program {
	t.Helper()
	env.mu.Lock()
	defer env.mu.Unlock()
	for _, p := range env.programs {
		if p.name == name {
			return p
		}
	}
	t.Fatalf("no program %q (api, worker, fakepay)", name)
	return nil
}

// AppName is the application_name a program's database connections
// carry (F3 A), as pg_stat_activity shows them: "ticketsmaster-api",
// "ticketsmaster-worker", "ticketsmaster-fakepay".
func AppName(program string) string { return "ticketsmaster-" + program }

// KillDBConnections ends every database connection of one program, as a
// Postgres restart or a failover would (pg_terminate_backend), and
// returns how many it ended. The pool reconnects on its next use.
func (env *Env) KillDBConnections(t testing.TB, program string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var n int
	err := env.DB.QueryRow(ctx, `
		SELECT count(*) FROM (
			SELECT pg_terminate_backend(pid) FROM pg_stat_activity
			WHERE datname = current_database() AND application_name = $1 AND pid <> pg_backend_pid()
		) ended`, AppName(program)).Scan(&n)
	if err != nil {
		t.Fatalf("kill %s's connections: %v", program, err)
	}
	return n
}

// LockRows runs query (a SELECT ... FOR UPDATE, say) in a transaction it
// keeps open, so the rows stay locked, and returns the function that
// releases them (rolls back). The cleanup releases them too.
func (env *Env) LockRows(t testing.TB, query string, args ...any) (release func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := env.DB.Begin(ctx)
	if err != nil {
		t.Fatalf("lock rows: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = tx.Rollback(ctx)
		})
	}
	t.Cleanup(release)
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		release()
		t.Fatalf("lock rows: %v", err)
	}
	return release
}

// Ready is the API's /readyz answer.
type Ready struct {
	Status int // 200 or 503
	// Checks is each dependency's state, "ok", "down" or "disabled", by
	// name: "database", "redis" (the cache) and "redis_limits".
	Checks map[string]string
}

// Readyz asks the API's /readyz. Its answer is reused for a second
// (readyCacheTTL): poll it with Eventually after breaking something.
func (env *Env) Readyz(t testing.TB) Ready {
	t.Helper()
	r, err := env.Anonymous().Send(http.MethodGet, "/readyz", nil)
	if err != nil {
		t.Fatalf("GET /readyz: %v", err)
	}
	var body struct {
		Checks map[string]string `json:"checks"`
	}
	r.JSON(t, &body)
	return Ready{Status: r.Status, Checks: body.Checks}
}

// EnableEndpoint enables fakepay's webhook endpoint again after it was
// disabled (FAKEPAY_DISABLE_AFTER), with our API key; the test fails
// unless fakepay answers 200.
func (fp *Fakepay) EnableEndpoint(t testing.TB) {
	t.Helper()
	fp.merchant(t, "/endpoint/enable").Expect(t, 200)
}

// Resend has fakepay send one event again (a delivered or exhausted one),
// with our API key; the test fails unless fakepay answers 200. Events
// lists the IDs.
func (fp *Fakepay) Resend(t testing.TB, eventID string) {
	t.Helper()
	fp.merchant(t, "/events/"+eventID+"/resend").Expect(t, 200)
}

// merchant sends POST path to fakepay with our API key.
func (fp *Fakepay) merchant(t testing.TB, path string) *Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, fp.client.base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fp.apiKey)
	resp, err := fp.client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

// FakepayEvent is one webhook event in fakepay's outbox.
type FakepayEvent struct {
	ID       string // "evt_…", the same on every retry
	Type     string // "payment.succeeded", ...
	Status   string // pending, delivered or exhausted
	Attempts int
}

// FakepayEvents lists fakepay's webhook events, oldest first (read from
// its schema: fakepay has no list endpoint).
func (env *Env) FakepayEvents(t testing.TB) []FakepayEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := env.DB.Query(ctx, `SELECT id, event_type, status, attempts FROM fakepay.outbox ORDER BY created_at, id`)
	if err != nil {
		t.Fatalf("fakepay events: %v", err)
	}
	defer rows.Close()
	var out []FakepayEvent
	for rows.Next() {
		var e FakepayEvent
		if err := rows.Scan(&e.ID, &e.Type, &e.Status, &e.Attempts); err != nil {
			t.Fatalf("fakepay events: %v", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("fakepay events: %v", err)
	}
	return out
}

// String names the link, for messages.
func (l *Link) String() string { return fmt.Sprintf("link %s → %s", l.name, l.target) }

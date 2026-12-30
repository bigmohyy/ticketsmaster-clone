// Package e2e starts the real programs (the API, fakepay and the worker) in
// the test process, wired together over real HTTP, each test on a database
// of its own (docs/api-design.md "Phase 2 design", 7.2). Tests call Start
// and talk to the servers through Clients, the way a fan's app and the
// payment provider do.
//
// The end-to-end tests run one at a time in a test process (no
// t.Parallel): the code shared by the three programs logs through slog's
// default logger, of which a process has one, and Start points it at the
// running test's log. Concurrency inside a test (Together) is fine.
//
// Without DATABASE_URL the tests skip themselves. REDIS_URL and
// RATE_LIMIT_REDIS_URL are optional, as for the API: each environment
// leases its own database number (1-15) on those servers.
package e2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/bigmohyy/ticketsmaster-clone/internal/app"
	"github.com/bigmohyy/ticketsmaster-clone/internal/app/api"
	"github.com/bigmohyy/ticketsmaster-clone/internal/app/fakepay"
	"github.com/bigmohyy/ticketsmaster-clone/internal/app/worker"
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/logging"
)

// Origin is the site the clients send as their Origin header; the API's
// CORS_ALLOWED_ORIGINS is set to it, so state-changing requests pass the
// Origin check.
const Origin = "http://e2e.test"

// WebhookPath is the API's payment webhook, where fakepay delivers.
const WebhookPath = "/api/v1/webhooks/fakepay"

const (
	// setupTimeout bounds creating the database and leasing Redis.
	setupTimeout = 2 * time.Minute
	// startTimeout bounds each program's start, until it reports ready.
	startTimeout = 30 * time.Second
	// stopTimeout bounds each program's stop: the servers give requests in
	// flight 10 s, then cut them off.
	stopTimeout = 20 * time.Second
	// logDumpLines is how many of the last log lines a failed test prints.
	logDumpLines = 300
)

// Settings overrides the environment's settings by name, the keys the
// programs read (`.env.example`). One map serves all three programs, each
// reading its own keys. An empty value means unset.
type Settings map[string]string

// running is set while an environment exists in this process.
var running atomic.Bool

// Env is one running system: the API, fakepay and the worker on a fresh
// copy of the seed data.
type Env struct {
	// APIURL and FakepayURL are the servers' base URLs (http://127.0.0.1:port).
	APIURL     string
	FakepayURL string
	// Fakepay drives the fake provider's test endpoints.
	Fakepay *Fakepay
	// DB is a pool on this environment's database, for checks a test can't
	// make through the API (and ExpireHoldNow).
	DB *pgxpool.Pool
	// CacheRedisURL and LimitsRedisURL are this environment's leased
	// databases on the cache Redis and redis-limits ("" when REDIS_URL or
	// RATE_LIMIT_REDIS_URL is unset), for a test checking what the API
	// stored there.
	CacheRedisURL  string
	LimitsRedisURL string
	// MetricsURLs are each program's metrics server ("api", "worker",
	// "fakepay": http://127.0.0.1:port/metrics). See Metric.
	MetricsURLs map[string]string

	t         *testing.T
	settings  map[string]string
	adminURL  string
	db        testDatabase
	redis     *redisLease
	logs      *logBook
	prevLog   *slog.Logger
	transport *http.Transport
	listeners []net.Listener
	spans     map[string]*tracetest.SpanRecorder // by program, set before any starts

	mu       sync.Mutex
	allowed  []*regexp.Regexp
	programs []*program       // the latest run of each, in start order
	links    map[string]*Link // nil unless WithLinks

	stopOnce   sync.Once
	stopErr    error
	stopByTest atomic.Bool
	webhookKey []byte
	fanCounter atomic.Int64
}

// program is one run of a program's Run.
type program struct {
	name string
	// run, ln and metricsLn start it again (StartProgram): the same
	// sockets, so its URLs stay the same.
	run           func(context.Context, app.Env) error
	ln, metricsLn *sharedListener // nil: none (the worker's public one)
	cancel        context.CancelFunc
	finished      chan struct{} // closed when Run has returned
	err           error         // Run's result, read after finished is closed
	// stoppedByTest is set by StopProgram, which hands the result to the
	// test: the cleanup doesn't judge this run again.
	stoppedByTest bool
}

// Option is something Start takes: Settings, WithLinks or WithLinksCut.
type Option interface{ apply(*startOptions) }

// startOptions is what Start's options add up to.
type startOptions struct {
	settings []Settings
	links    bool
	cut      []string // links cut before any program starts (WithLinksCut)
}

func (s Settings) apply(o *startOptions) { o.settings = append(o.settings, s) }

// withLinks is WithLinks's option.
type withLinks struct{}

func (withLinks) apply(o *startOptions) { o.links = true }

// WithLinks puts a proxy on every connection a test may break (Link,
// group 7): Postgres, the cache Redis, the limits Redis, the API's calls
// to fakepay and fakepay's webhooks. Without it the programs connect
// directly, as in every other test.
func WithLinks() Option { return withLinks{} }

// withLinksCut is WithLinksCut's option.
type withLinksCut []string

func (w withLinksCut) apply(o *startOptions) { o.links, o.cut = true, append(o.cut, w...) }

// WithLinksCut is WithLinks with the named links already cut when the
// programs start, as a dependency that is down from the beginning; the test
// restores them with Link(t, name).Restore(). A Redis link whose URL isn't
// configured skips the test, as Link does.
func WithLinksCut(names ...string) Option { return withLinksCut(names) }

// Start starts the API, fakepay and the worker on a new copy of the seed
// data, with the harness's settings and the overrides. They stop when the
// test ends; the test then also fails if any didn't stop cleanly or logged
// an ERROR line it didn't allow (AllowErrors).
func Start(t *testing.T, opts ...Option) *Env {
	t.Helper()
	var o startOptions
	for _, opt := range opts {
		opt.apply(&o)
	}
	overrides := o.settings
	env := newEnv(t, overrides)

	apiLn, fakepayLn := env.listen(t), env.listen(t)
	env.APIURL = "http://" + apiLn.Addr().String()
	env.FakepayURL = "http://" + fakepayLn.Addr().String()
	metricsLns := map[string]*sharedListener{}
	for _, name := range []string{"api", "worker", "fakepay"} {
		metricsLns[name] = newSharedListener(env.listenMetrics(t, name))
	}
	env.fillSettings(overrides)
	if o.links {
		env.startLinks(t, apiLn.Addr().String(), fakepayLn.Addr().String())
		for _, name := range o.cut {
			env.Link(t, name).Cut()
		}
	}
	env.Fakepay = &Fakepay{client: env.newClient(env.FakepayURL, ""), apiKey: env.settings["FAKEPAY_API_KEY"]}

	// fakepay first: the API calls it, and it only calls the API later.
	if err := env.startProgram("fakepay", fakepay.Run, newSharedListener(fakepayLn), metricsLns["fakepay"]); err != nil {
		t.Fatal(err)
	}
	if err := env.startProgram("api", api.Run, newSharedListener(apiLn), metricsLns["api"]); err != nil {
		t.Fatal(err)
	}
	if err := env.startProgram("worker", worker.Run, nil, metricsLns["worker"]); err != nil {
		t.Fatal(err)
	}
	return env
}

// StartAPIErr starts only the API, with the harness's settings and the
// overrides, expecting it to refuse to start, and returns the error its Run
// returned. The test fails if the API starts.
func StartAPIErr(t *testing.T, overrides Settings) error {
	t.Helper()
	return startAloneErr(t, "api", overrides, true)
}

// StartOwnMetricsErr starts only the named program ("api", "worker" or
// "fakepay") with the harness's settings and the overrides, but without
// the harness's metrics socket, so it opens its own from its metrics
// address and port settings; it expects the program to refuse to start
// and returns the error its Run returned. The overrides must make that
// socket fail (an address not on this machine), or a development program
// holding the default port could be in the way.
func StartOwnMetricsErr(t *testing.T, program string, overrides Settings) error {
	t.Helper()
	return startAloneErr(t, program, overrides, false)
}

// startAloneErr is StartAPIErr and StartOwnMetricsErr.
func startAloneErr(t *testing.T, name string, overrides Settings, metricsSocket bool) error {
	t.Helper()
	runs := map[string]func(context.Context, app.Env) error{"api": api.Run, "worker": worker.Run, "fakepay": fakepay.Run}
	run, ok := runs[name]
	if !ok {
		t.Fatalf("no program %q", name)
	}
	env := newEnv(t, []Settings{overrides})
	// The refusal is returned to the test, which judges it: the cleanup
	// doesn't report it again as an unclean stop.
	env.stopByTest.Store(true)
	// The public sockets are the harness's, so a program never tries the
	// default port (a development API or fakepay may hold it); the worker
	// has none.
	apiLn, fakepayLn := env.listen(t), env.listen(t)
	env.APIURL = "http://" + apiLn.Addr().String()
	env.FakepayURL = "http://" + fakepayLn.Addr().String()
	var ln *sharedListener
	if public := map[string]net.Listener{"api": apiLn, "fakepay": fakepayLn}[name]; public != nil {
		ln = newSharedListener(public)
	}
	// Its own metrics socket too, unless the test is about the program's.
	var metricsLn *sharedListener
	if metricsSocket {
		metricsLn = newSharedListener(env.listenMetrics(t, name))
	}
	// Nothing else is started: the API only calls fakepay when a fan pays,
	// and fakepay the API when it delivers an event.
	env.fillSettings([]Settings{overrides})
	err := env.startProgram(name, run, ln, metricsLn)
	if err == nil {
		t.Fatalf("%s started; the test expected it to refuse", name)
	}
	var refused *startRefusedError
	if !errors.As(err, &refused) {
		t.Fatal(err) // not ready in time: neither started nor refused
	}
	return refused.err
}

// newEnv creates the database and leases Redis, and registers the cleanup.
func newEnv(t *testing.T, overrides []Settings) *Env {
	t.Helper()
	adminURL := os.Getenv("DATABASE_URL")
	if adminURL == "" {
		t.Skip("DATABASE_URL not set: the end-to-end tests need Postgres")
	}
	if !running.CompareAndSwap(false, true) {
		t.Fatal("an end-to-end environment is already running in this process: e2e tests must not call t.Parallel")
	}
	env := &Env{
		t:         t,
		adminURL:  adminURL,
		logs:      &logBook{},
		transport: &http.Transport{MaxIdleConnsPerHost: 100},
	}
	// One cleanup doing everything in order; it copes with a setup that
	// failed halfway.
	t.Cleanup(env.cleanup)

	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	db, err := createTestDatabase(ctx, adminURL)
	if err != nil {
		t.Fatalf("e2e database: %v", err)
	}
	env.db = db
	env.redis, err = leaseRedis(ctx, adminURL, os.Getenv("REDIS_URL"), os.Getenv("RATE_LIMIT_REDIS_URL"))
	if err != nil {
		t.Fatalf("e2e Redis: %v", err)
	}
	env.CacheRedisURL, env.LimitsRedisURL = env.redis.cacheURL, env.redis.limitsURL
	env.DB, err = pgxpool.New(ctx, db.url)
	if err != nil {
		t.Fatalf("e2e database pool: %v", err)
	}

	// The shared code's log lines go to this test's log from here on.
	env.prevLog = slog.Default()
	slog.SetDefault(logging.New("development", logLevel(overrides), env.logs))
	return env
}

// fillSettings builds the settings every program reads: the harness's
// defaults, then the overrides.
func (env *Env) fillSettings(overrides []Settings) {
	apiKey := randomHex(24)
	webhookSecret := randomSecret()
	s := map[string]string{
		"ENV":          "development",
		"LOG_LEVEL":    "info",
		"DATABASE_URL": env.db.url,

		// The API. PORT is never listened on (each server gets the
		// harness's socket) but must be valid.
		"PORT":                     "8081",
		"REDIS_URL":                env.redis.cacheURL,
		"RATE_LIMIT_REDIS_URL":     env.redis.limitsURL,
		"CORS_ALLOWED_ORIGINS":     Origin,
		"SESSION_TOKEN_SECRET":     randomSecret(),
		"RATE_LIMIT_KEY_SECRET":    randomSecret(),
		"PAYMENT_PROVIDER_URL":     env.FakepayURL,
		"PAYMENT_PROVIDER_API_KEY": apiKey,
		"PAYMENT_WEBHOOK_SECRET":   webhookSecret,
		// Every test signs its fans up from one IP; 10 an hour (the
		// default) is too few. A test of the signup limit sets it lower.
		"RATE_LIMIT_SIGNUP": "1000/1h",
		// These tests check behaviour, not latency. Under -race, with every
		// package running at once, a signup (argon2id, then the API pool's
		// first connections) took up to 10.3 s and was cut by the default
		// 10 s budget (503 timeout); the largest the config accepts, below
		// the server's 15 s write timeout, keeps that a pass.
		"REQUEST_TIMEOUT": "14s",

		// fakepay: its URLs point at the harness's sockets, the secrets
		// match the API's, and deliveries run fast (a poll every 50 ms,
		// retries from 100 ms), so tests of retries take seconds.
		"FAKEPAY_PORT":          "8090",
		"FAKEPAY_PUBLIC_URL":    env.FakepayURL,
		"FAKEPAY_WEBHOOK_URL":   env.APIURL + WebhookPath,
		"FAKEPAY_SECRET":        webhookSecret,
		"FAKEPAY_API_KEY":       apiKey,
		"FAKEPAY_POLL_INTERVAL": "50ms",
		"FAKEPAY_RETRY_BASE":    "100ms",
		"FAKEPAY_RETRY_MAX":     "2s",
	}
	for _, o := range overrides {
		for k, v := range o {
			s[k] = v
		}
	}
	env.settings = s
	env.webhookKey, _ = base64.StdEncoding.DecodeString(s["PAYMENT_WEBHOOK_SECRET"])
}

// startRefusedError is a program whose Run returned before it was ready.
type startRefusedError struct {
	name string
	err  error
}

func (e *startRefusedError) Error() string {
	return fmt.Sprintf("%s didn't start: %v", e.name, e.err)
}

// startProgram runs a program's Run in a goroutine and waits until it
// reports ready, returns (a *startRefusedError), or startTimeout passes.
func (env *Env) startProgram(name string, run func(context.Context, app.Env) error, ln, metricsLn *sharedListener) error {
	ready := make(chan struct{})
	var readyOnce sync.Once
	ctx, cancel := context.WithCancel(context.Background())
	p := &program{name: name, run: run, ln: ln, metricsLn: metricsLn, cancel: cancel, finished: make(chan struct{})}
	env.mu.Lock()
	replaced := false
	for i, old := range env.programs {
		if old.name == name {
			env.programs[i], replaced = p, true
		}
	}
	if !replaced {
		env.programs = append(env.programs, p)
	}
	env.mu.Unlock()

	settings := env.settings
	// Every span, in memory (step 3c): each program its own provider, as
	// each has in production, so a test reads what each recorded (Spans).
	// A test setting OTEL_EXPORTER_OTLP_ENDPOINT gets the programs' own
	// providers instead, sending to that collector (Spans is then empty).
	var tp trace.TracerProvider
	if settings["OTEL_EXPORTER_OTLP_ENDPOINT"] == "" {
		// A restarted program (StartProgram) records into the same
		// recorder, so Spans keeps what its earlier run ended.
		env.mu.Lock()
		if env.spans == nil {
			env.spans = map[string]*tracetest.SpanRecorder{}
		}
		recorder := env.spans[name]
		if recorder == nil {
			recorder = tracetest.NewSpanRecorder()
			env.spans[name] = recorder
		}
		env.mu.Unlock()
		tp = sdktrace.NewTracerProvider(
			sdktrace.WithSampler(sdktrace.AlwaysSample()),
			sdktrace.WithSpanProcessor(recorder),
		)
	}
	go func() {
		defer close(p.finished)
		p.err = run(ctx, app.Env{
			Getenv:          func(key string) string { return settings[key] },
			Stdout:          env.logs,
			Listener:        ln.view(),
			MetricsListener: metricsLn.view(),
			Ready:           func(string) { readyOnce.Do(func() { close(ready) }) },
			TracerProvider:  tp,
		})
	}()

	select {
	case <-ready:
		return nil
	case <-p.finished:
		return &startRefusedError{name: name, err: p.err}
	case <-time.After(startTimeout):
		return fmt.Errorf("%s not ready after %s", name, startTimeout)
	}
}

// Stop stops every program, as a stop signal does, and returns their
// errors (nil when all stopped cleanly). A test that calls it judges the
// result itself; otherwise the cleanup stops them and fails the test on an
// error.
func (env *Env) Stop() error {
	env.stopByTest.Store(true)
	return env.stop()
}

// StopAsync starts stopping every program and returns at once; the
// channel receives Stop's result. For a test that keeps talking to a
// server while it shuts down.
func (env *Env) StopAsync() <-chan error {
	env.stopByTest.Store(true)
	done := make(chan error, 1)
	go func() { done <- env.stop() }()
	return done
}

// stop cancels every program's context and waits for each Run to return.
func (env *Env) stop() error {
	env.stopOnce.Do(func() {
		env.mu.Lock()
		programs := append([]*program(nil), env.programs...)
		env.mu.Unlock()
		for _, p := range programs {
			p.cancel() // all at once, as one stop signal stops every program
		}
		var errs []error
		for _, p := range programs {
			select {
			case <-p.finished:
				if p.err != nil && !p.stoppedByTest {
					errs = append(errs, fmt.Errorf("%s: %w", p.name, p.err))
				}
			case <-time.After(stopTimeout):
				errs = append(errs, fmt.Errorf("%s didn't stop within %s", p.name, stopTimeout))
			}
		}
		env.stopErr = errors.Join(errs...)
	})
	return env.stopErr
}

// cleanup stops the programs, puts everything back, and checks the run.
func (env *Env) cleanup() {
	t := env.t
	stopErr := env.stop()
	env.transport.CloseIdleConnections()
	for _, ln := range env.listeners {
		_ = ln.Close() // the real sockets: each server only closed its view
	}
	for _, l := range env.links {
		l.close()
	}
	if env.prevLog != nil {
		slog.SetDefault(env.prevLog)
	}
	if env.DB != nil {
		env.DB.Close()
	}
	if env.redis != nil {
		env.redis.release()
	}
	if env.db.name != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := dropTestDatabase(ctx, env.adminURL, env.db); err != nil {
			t.Errorf("e2e cleanup: %v", err)
		}
		cancel()
	}
	running.Store(false)

	if stopErr != nil && !env.stopByTest.Load() {
		t.Errorf("the programs didn't stop cleanly: %v", stopErr)
	}
	lines := env.logs.Lines()
	env.mu.Lock()
	allowed := env.allowed
	env.mu.Unlock()
	if bad := errorLines(lines, allowed); len(bad) > 0 {
		if len(bad) > 10 {
			bad = append(bad[:10], fmt.Sprintf("... and %d more", len(bad)-10))
		}
		t.Errorf("ERROR in the programs' logs (AllowErrors if the test expects it):\n%s", strings.Join(bad, "\n"))
	}
	if t.Failed() {
		if len(lines) > logDumpLines {
			lines = lines[len(lines)-logDumpLines:]
		}
		t.Logf("the programs' last %d log lines:\n%s", len(lines), strings.Join(lines, "\n"))
	}
}

// AllowErrors lets the test pass with ERROR lines matching pattern (a
// regular expression), for a test that causes one on purpose.
func (env *Env) AllowErrors(pattern string) {
	re := regexp.MustCompile(pattern)
	env.mu.Lock()
	env.allowed = append(env.allowed, re)
	env.mu.Unlock()
}

// Logs returns every log line so far: each program's own (service=api,
// worker or fakepay) and the shared code's (no service).
func (env *Env) Logs() []string {
	return env.logs.Lines()
}

// Spans returns the spans a program ("api", "worker", "fakepay") has
// ended so far, oldest first. Every span is recorded (no sampling), unless
// the test set OTEL_EXPORTER_OTLP_ENDPOINT (then none here).
func (env *Env) Spans(program string) []sdktrace.ReadOnlySpan {
	env.mu.Lock()
	recorder := env.spans[program]
	env.mu.Unlock()
	if recorder == nil {
		return nil
	}
	return recorder.Ended()
}

// listen opens a socket on a free port of the loopback interface.
func (env *Env) listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	env.listeners = append(env.listeners, ln)
	return ln
}

// listenMetrics opens the socket of a program's metrics server and
// records its URL.
func (env *Env) listenMetrics(t *testing.T, program string) net.Listener {
	t.Helper()
	ln := env.listen(t)
	if env.MetricsURLs == nil {
		env.MetricsURLs = map[string]string{}
	}
	env.MetricsURLs[program] = "http://" + ln.Addr().String() + "/metrics"
	return ln
}

// logLevel is the level of the shared code's logger: LOG_LEVEL from the
// overrides, else info (the harness's default).
func logLevel(overrides []Settings) slog.Level {
	raw := "info"
	for _, o := range overrides {
		if v, ok := o["LOG_LEVEL"]; ok && v != "" {
			raw = v
		}
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(raw)); err != nil {
		return slog.LevelInfo
	}
	return level
}

// randomSecret returns 32 random bytes in standard base64, the shape of
// every secret setting.
func randomSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand's documented contract)
	return base64.StdEncoding.EncodeToString(b)
}

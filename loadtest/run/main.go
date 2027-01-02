// Command run runs a load-test scenario on the load-test stack and ends it
// with the SQL check (docs/api-design.md 7.5, steps 4c and 4d). Two
// scenarios:
//
//	go run ./loadtest/run -fresh rush            # the on-sale rush (4c), 2,000 fans
//	go run ./loadtest/run -fresh pay             # payments under load (4d), 500 fans
//	go run ./loadtest/run -fresh -expiry pay     # with late and abandoned payments
//
// -fresh first wipes the stack, starts it again and generates its data
// (about two minutes); without it the stack must be up, generated, running
// the same settings (-expiry or not), and the scenario's event untouched
// (one run of each scenario per fresh stack). -expiry (pay only) starts
// the stack with loadtest/compose.expiry.yaml's short holds and grace, so
// pages end within the run. Then it:
//
//  1. runs the SQL check, which must pass before the load too;
//  2. runs the scenario's k6 script (loadtest/k6/rush.js or pay.js) in the
//     stack's lt-k6 container; for pay, it first writes the plan each fan
//     follows (loadtest/out/pay-plan.json) and, while k6 runs, resends the
//     resend fans' delivered events through fakepay;
//  3. waits until the stack has settled: no payment still pending with a
//     checkout page, fakepay's webhook outbox empty, no refund still owed
//     (at most 2 minutes, 3 for pay, or the run fails);
//  4. runs the SQL check again, and for pay compares every fan's payments
//     with what its behaviour must leave;
//  5. prints the report and saves it with k6's whole summary in
//     loadtest/out/results.
//
// It exits 1 when the check (or pay's comparison) finds a problem or the
// stack doesn't settle. Response times and error rates never fail a run:
// step 5 sets limits.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/check"
	"github.com/bigmohyy/ticketsmaster-clone/loadtest/internal/stack"
)

const (
	composeFile = "loadtest/compose.yaml"
	expiryFile  = "loadtest/compose.expiry.yaml"
	envFile     = "loadtest/loadtest.env"
	outDir      = "loadtest/out"
	resultsDir  = "loadtest/out/results"
	planFile    = "pay-plan.json" // in outDir, /out in k6's container
	k6Container = "ticketsmaster-loadtest-k6"
	fakepayURL  = "http://localhost:8190"
)

// The scenarios.
const (
	rush = "rush"
	pay  = "pay"
)

// appServices are the services whose settings -expiry changes.
var appServices = []string{"lt-api-1", "lt-api-2", "lt-worker"}

// settings are the flags.
type settings struct {
	scenario string
	fresh    bool
	expiry   bool
	fans     int
	dbURL    string
	apis     []string // the API servers' URLs from this machine, for /readyz
}

func main() {
	s := settings{apis: []string{"http://localhost:8181", "http://localhost:8182"}}
	flag.BoolVar(&s.fresh, "fresh", false, "wipe the stack, start it again and generate its data first")
	flag.IntVar(&s.fans, "fans", 0, "fans, each its own virtual user (default: 2,000 for rush, 500 for pay)")
	flag.BoolVar(&s.expiry, "expiry", false, "pay only: short holds and grace, with late and abandoned payments")
	flag.StringVar(&s.dbURL, "db", stack.DefaultDatabaseURL, "the stack's Postgres")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "usage: go run ./loadtest/run [-fresh] [-fans N] rush\n       go run ./loadtest/run [-fresh] [-fans N] [-expiry] pay")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 || (flag.Arg(0) != rush && flag.Arg(0) != pay) || (s.expiry && flag.Arg(0) != pay) {
		flag.Usage()
		os.Exit(2)
	}
	s.scenario = flag.Arg(0)
	if s.fans == 0 {
		s.fans = map[string]int{rush: 2000, pay: 500}[s.scenario]
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ok, err := run(ctx, s, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
	if !ok {
		os.Exit(1)
	}
}

// run runs the scenario and reports whether the run passed.
func run(ctx context.Context, s settings, out io.Writer) (bool, error) {
	if s.fans < 1 {
		return false, errors.New("-fans must be at least 1")
	}
	files := composeFiles(s.expiry)
	if s.fresh {
		for _, args := range [][]string{
			append(append([]string{"docker", "compose"}, files...), "down", "-v"),
			append(append([]string{"docker", "compose"}, files...), "up", "-d", "--build", "--wait"),
			{"go", "run", "./loadtest/gen"},
		} {
			fmt.Fprintln(out, ">", strings.Join(args, " "))
			if err := command(ctx, out, args...); err != nil {
				return false, err
			}
		}
	} else if err := checkSettings(ctx, files, s.expiry); err != nil {
		return false, err
	}
	for _, api := range s.apis {
		if err := waitReady(ctx, api+"/readyz", time.Minute); err != nil {
			return false, err
		}
	}
	var m manifest
	if err := readJSON(filepath.Join(outDir, "manifest.json"), &m); err != nil {
		return false, fmt.Errorf("read the generator's manifest (run with -fresh, or go run ./loadtest/gen): %w", err)
	}
	if s.fans > m.Fans {
		return false, fmt.Errorf("-fans %d, but the generator made %d", s.fans, m.Fans)
	}
	event := m.RushEvent
	if s.scenario == pay {
		event = m.BigEvent
	}

	pool, err := stack.Connect(ctx, s.dbURL, "ticketsmaster-loadrun")
	if err != nil {
		return false, err
	}
	defer pool.Close()
	if err := checkUntouched(ctx, pool, event.EventID); err != nil {
		return false, err
	}
	problems, err := check.Run(ctx, pool)
	if err != nil {
		return false, err
	}
	if len(problems) > 0 {
		check.Print(out, problems)
		return false, errors.New("the SQL check fails before the run: wipe the stack and start again (-fresh)")
	}
	fmt.Fprintln(out, "ok    the SQL check passes before the run")

	var plan payPlan
	var resends *resender
	if s.scenario == pay {
		ids, err := readFanIDs(filepath.Join(outDir, m.FansFile), s.fans)
		if err != nil {
			return false, err
		}
		plan = makePlan(event.EventID, ids, m.SectionIDs, s.expiry)
		if err := writePlan(filepath.Join(outDir, planFile), plan); err != nil {
			return false, err
		}
		key, err := readAPIKey(envFile)
		if err != nil {
			return false, err
		}
		resends = newResender(pool, fakepayURL, key, plan)
	}

	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		return false, err
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	name := s.scenario + "-" + stamp
	fmt.Fprintf(out, "> k6: %s, %d fans\n", s.scenario, s.fans)
	started := time.Now()
	stopResends := make(chan struct{})
	resendDone := make(chan error, 1)
	if resends != nil {
		go func() { resendDone <- resends.run(ctx, stopResends) }()
	} else {
		resendDone <- nil
	}
	peak, err := runK6(ctx, out, s.scenario, s.fans, "/out/results/"+name+".json")
	close(stopResends)
	if resendErr := <-resendDone; err == nil && resendErr != nil {
		err = fmt.Errorf("resend events: %w", resendErr)
	}
	if err != nil {
		return false, err
	}
	took := time.Since(started)

	within := 2 * time.Minute
	if s.scenario == pay {
		within = 3 * time.Minute
	}
	settleErr := waitSettled(ctx, pool, within)
	problems, err = check.Run(ctx, pool)
	if err != nil {
		return false, err
	}
	var summary k6Summary
	if err := readJSON(filepath.Join(resultsDir, name+".json"), &summary); err != nil {
		return false, fmt.Errorf("read k6's summary: %w", err)
	}
	facts, err := readFacts(ctx, pool, event.EventID)
	if err != nil {
		return false, err
	}
	d := reportData{
		scenario: s.scenario, expiry: s.expiry, fans: s.fans, event: event, took: took, summary: summary,
		facts: facts, k6Peak: peak, settleErr: settleErr, problems: problems,
	}
	if s.scenario == pay {
		if d.byBehaviour, err = judge(ctx, pool, plan); err != nil {
			return false, err
		}
		if d.webhooks, err = readWebhookFacts(ctx, pool); err != nil {
			return false, err
		}
		d.resent = resends.summary()
	}

	var report bytes.Buffer
	writeReport(&report, d)
	reportPath := filepath.Join(resultsDir, name+".txt")
	if err := os.WriteFile(reportPath, report.Bytes(), 0o644); err != nil {
		return false, err
	}
	_, _ = out.Write(report.Bytes())
	fmt.Fprintf(out, "saved: %s and %s\n", reportPath, filepath.Join(resultsDir, name+".json"))
	return d.passed(), nil
}

// composeFiles are the compose files for the settings: -f compose.yaml,
// and with -expiry the override.
func composeFiles(expiry bool) []string {
	files := []string{"-f", composeFile}
	if expiry {
		files = append(files, "-f", expiryFile)
	}
	return files
}

// checkSettings refuses a running stack whose programs were started with
// other settings than this run's (-expiry or not): compose's hash of each
// service's settings, against the one its container was created with.
func checkSettings(ctx context.Context, files []string, expiry bool) error {
	args := append(append([]string{"compose"}, files...), "config", "--hash", strings.Join(appServices, ","))
	b, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return fmt.Errorf("read the stack's settings: %w", err)
	}
	want := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if svc, hash, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			want[svc] = hash
		}
	}
	for _, svc := range appServices {
		got, err := exec.CommandContext(ctx, "docker", "inspect", "--format",
			`{{index .Config.Labels "com.docker.compose.config-hash"}}`, "ticketsmaster-loadtest-"+svc+"-1").Output()
		if err != nil {
			return fmt.Errorf("%s isn't running: start the stack (run with -fresh)", svc)
		}
		if strings.TrimSpace(string(got)) != want[svc] {
			mode := "without -expiry"
			if expiry {
				mode = "with -expiry"
			}
			return fmt.Errorf("%s runs with other settings than a run %s: run with -fresh", svc, mode)
		}
	}
	return nil
}

// manifest is what the runner reads of the generator's manifest.
type manifest struct {
	Fans       int       `json:"fans"`
	FansFile   string    `json:"fans_file"`
	SectionIDs []int64   `json:"section_ids"`
	BigEvent   eventInfo `json:"big_event"`
	RushEvent  eventInfo `json:"rush_event"`
}

type eventInfo struct {
	EventID int64  `json:"event_id"`
	Name    string `json:"name"`
	Tickets int    `json:"tickets"`
}

// checkUntouched refuses an event someone already bought from or held:
// each scenario runs once per fresh generation.
func checkUntouched(ctx context.Context, pool *pgxpool.Pool, eventID int64) error {
	var touched bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM holds WHERE event_id = $1)
		OR EXISTS (SELECT 1 FROM tickets WHERE event_id = $1 AND ticket_status <> 'available')`, eventID).Scan(&touched); err != nil {
		return fmt.Errorf("look at the event: %w", err)
	}
	if touched {
		return errors.New("the scenario's event already has holds or sales: one run per fresh stack (run with -fresh)")
	}
	return nil
}

// runK6 runs the scenario's script in the stack's k6 container, its output
// streamed, and returns the container's peak memory as Docker reports it
// (sampled every 2 s; "" if never read).
func runK6(ctx context.Context, out io.Writer, scenario string, fans int, summaryPath string) (string, error) {
	// A leftover container of a killed run would block the name.
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", k6Container).Run()
	cmd := exec.CommandContext(ctx, "docker", "compose", "-f", composeFile, "--profile", "k6", "run", "--rm",
		"--name", k6Container,
		"-e", fmt.Sprintf("FANS=%d", fans),
		"-e", "RESULTS="+summaryPath,
		"-e", "PLAN=/out/"+planFile,
		"lt-k6", "run", "--quiet", "/scripts/"+scenario+".js")
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start k6: %w", err)
	}
	peakCh := make(chan string, 1)
	stopSampling := make(chan struct{})
	go func() { peakCh <- samplePeakMemory(ctx, k6Container, stopSampling) }()
	err := cmd.Wait()
	close(stopSampling)
	peak := <-peakCh
	if err != nil {
		return peak, fmt.Errorf("k6: %w", err)
	}
	return peak, nil
}

// samplePeakMemory reads the container's memory every 2 s until stop, and
// returns the highest reading, as Docker prints it ("1.2GiB").
func samplePeakMemory(ctx context.Context, container string, stop <-chan struct{}) string {
	var peak string
	var peakBytes float64
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return peak
		case <-ctx.Done():
			return peak
		case <-tick.C:
		}
		b, err := exec.CommandContext(ctx, "docker", "stats", "--no-stream", "--format", "{{.MemUsage}}", container).Output()
		if err != nil {
			continue // not started yet, or already gone
		}
		used, _, _ := strings.Cut(strings.TrimSpace(string(b)), " / ")
		if n, ok := parseSize(used); ok && n > peakBytes {
			peak, peakBytes = used, n
		}
	}
}

// parseSize reads Docker's sizes: "512KiB", "1.5MiB", "2GiB", "900B".
func parseSize(s string) (float64, bool) {
	units := []struct {
		suffix string
		scale  float64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}, {"kB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"B", 1}}
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			var v float64
			if _, err := fmt.Sscanf(num, "%g", &v); err != nil {
				return 0, false
			}
			return v * u.scale, true
		}
	}
	return 0, false
}

// waitSettled waits until no payment is pending with a checkout page,
// fakepay has no webhook left to send, and no refund is still owed.
func waitSettled(ctx context.Context, pool *pgxpool.Pool, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		var paying, outbox, owed int64
		if err := pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM payments WHERE payment_status = 'pending' AND checkout_url IS NOT NULL),
				(SELECT count(*) FROM fakepay.outbox WHERE status = 'pending'),
				(SELECT count(*) FROM payments WHERE refund_due_at IS NOT NULL AND payment_status <> 'refunded')`).Scan(&paying, &outbox, &owed); err != nil {
			return fmt.Errorf("look at what is still moving: %w", err)
		}
		if paying == 0 && outbox == 0 && owed == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not settled after %s: %d payments still pending with a checkout page, %d webhooks still to send, %d refunds still owed",
				within, paying, outbox, owed)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// facts are what the database says of the scenario's event after the run.
type facts struct {
	sold, held, available int64
	fansWithOrder         int64
	orders                int64
	activeHolds           int64
}

func readFacts(ctx context.Context, pool *pgxpool.Pool, eventID int64) (facts, error) {
	var f facts
	err := pool.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE ticket_status = 'sold'),
			count(*) FILTER (WHERE ticket_status = 'held'),
			count(*) FILTER (WHERE ticket_status = 'available'),
			(SELECT count(DISTINCT o.user_id) FROM orders o JOIN payments p USING (payment_id) JOIN holds h USING (hold_id) WHERE h.event_id = $1),
			(SELECT count(*) FROM orders o JOIN payments p USING (payment_id) JOIN holds h USING (hold_id) WHERE h.event_id = $1),
			(SELECT count(*) FROM holds WHERE event_id = $1 AND hold_status = 'active')
		FROM tickets WHERE event_id = $1`, eventID).Scan(&f.sold, &f.held, &f.available, &f.fansWithOrder, &f.orders, &f.activeHolds)
	if err != nil {
		return f, fmt.Errorf("read the run's results: %w", err)
	}
	return f, nil
}

// command runs a program with its output streamed to out.
func command(ctx context.Context, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// waitReady polls url until it answers 200.
func waitReady(ctx context.Context, url string, within time.Duration) error {
	deadline := time.Now().Add(within)
	client := &http.Client{Timeout: 3 * time.Second}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s not ready after %s: %w (is the stack up? run with -fresh)", url, within, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// readJSON decodes a JSON file into v.
func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

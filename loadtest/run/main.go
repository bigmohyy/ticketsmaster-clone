// Command run runs a load-test scenario on the load-test stack and ends it
// with the SQL check (docs/api-design.md 7.5, step 4c, R7 A). One scenario
// for now, the on-sale rush:
//
//	go run ./loadtest/run -fresh rush
//
// -fresh first wipes the stack, starts it again and generates its data
// (about two minutes); without it the stack must be up, generated, and its
// rush event untouched (one rush per fresh stack). Then it:
//
//  1. runs the SQL check, which must pass before the load too;
//  2. runs k6's rush script (loadtest/k6/rush.js) in the stack's lt-k6
//     container, 2,000 fans by default;
//  3. waits until the stack has settled: no payment still pending with a
//     checkout page, fakepay's webhook outbox empty (at most 2 minutes, or
//     the run fails);
//  4. runs the SQL check again;
//  5. prints the report (tickets sold, fans' outcomes, answers by status,
//     response times, k6's peak memory, the check) and saves it with k6's
//     whole summary in loadtest/out/results.
//
// It exits 1 when the check finds a problem or the stack doesn't settle.
// Response times and error rates never fail a run: step 5 sets limits.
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
	composeFile  = "loadtest/compose.yaml"
	outDir       = "loadtest/out"
	resultsDir   = "loadtest/out/results"
	k6Container  = "ticketsmaster-loadtest-k6"
	settleWithin = 2 * time.Minute
)

// settings are the flags.
type settings struct {
	scenario string
	fresh    bool
	fans     int
	dbURL    string
	apis     []string // the API servers' URLs from this machine, for /readyz
}

func main() {
	s := settings{apis: []string{"http://localhost:8181", "http://localhost:8182"}}
	flag.BoolVar(&s.fresh, "fresh", false, "wipe the stack, start it again and generate its data first")
	flag.IntVar(&s.fans, "fans", 2000, "fans in the rush, each its own virtual user")
	flag.StringVar(&s.dbURL, "db", stack.DefaultDatabaseURL, "the stack's Postgres")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "usage: go run ./loadtest/run [-fresh] [-fans N] rush")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 || flag.Arg(0) != "rush" {
		flag.Usage()
		os.Exit(2)
	}
	s.scenario = flag.Arg(0)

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
	if s.fresh {
		for _, args := range [][]string{
			{"docker", "compose", "-f", composeFile, "down", "-v"},
			{"docker", "compose", "-f", composeFile, "up", "-d", "--build", "--wait"},
			{"go", "run", "./loadtest/gen"},
		} {
			fmt.Fprintln(out, ">", strings.Join(args, " "))
			if err := command(ctx, out, args...); err != nil {
				return false, err
			}
		}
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

	pool, err := stack.Connect(ctx, s.dbURL, "ticketsmaster-loadrun")
	if err != nil {
		return false, err
	}
	defer pool.Close()
	if err := checkUntouched(ctx, pool, m.RushEvent.EventID); err != nil {
		return false, err
	}
	problems, err := check.Run(ctx, pool)
	if err != nil {
		return false, err
	}
	if len(problems) > 0 {
		check.Print(out, problems)
		return false, errors.New("the SQL check fails before the rush: wipe the stack and start again (-fresh)")
	}
	fmt.Fprintln(out, "ok    the SQL check passes before the rush")

	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		return false, err
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	summaryName := "rush-" + stamp + ".json"
	fmt.Fprintf(out, "> k6: the rush, %d fans\n", s.fans)
	started := time.Now()
	peak, err := runK6(ctx, out, s.fans, "/out/results/"+summaryName)
	if err != nil {
		return false, err
	}
	took := time.Since(started)

	settleErr := waitSettled(ctx, pool, settleWithin)
	problems, err = check.Run(ctx, pool)
	if err != nil {
		return false, err
	}
	var summary k6Summary
	if err := readJSON(filepath.Join(resultsDir, summaryName), &summary); err != nil {
		return false, fmt.Errorf("read k6's summary: %w", err)
	}
	facts, err := readFacts(ctx, pool, m.RushEvent.EventID)
	if err != nil {
		return false, err
	}

	var report bytes.Buffer
	writeReport(&report, reportData{
		fans: s.fans, event: m.RushEvent, took: took, summary: summary, facts: facts,
		k6Peak: peak, settleErr: settleErr, problems: problems,
	})
	reportPath := filepath.Join(resultsDir, "rush-"+stamp+".txt")
	if err := os.WriteFile(reportPath, report.Bytes(), 0o644); err != nil {
		return false, err
	}
	_, _ = out.Write(report.Bytes())
	fmt.Fprintf(out, "saved: %s and %s\n", reportPath, filepath.Join(resultsDir, summaryName))
	return settleErr == nil && len(problems) == 0, nil
}

// manifest is what the runner reads of the generator's manifest.
type manifest struct {
	Fans      int       `json:"fans"`
	RushEvent eventInfo `json:"rush_event"`
}

type eventInfo struct {
	EventID int64  `json:"event_id"`
	Name    string `json:"name"`
	Tickets int    `json:"tickets"`
}

// checkUntouched refuses a rush event someone already bought from or held:
// each rush starts from a fresh generation.
func checkUntouched(ctx context.Context, pool *pgxpool.Pool, eventID int64) error {
	var touched bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM holds WHERE event_id = $1)
		OR EXISTS (SELECT 1 FROM tickets WHERE event_id = $1 AND ticket_status <> 'available')`, eventID).Scan(&touched); err != nil {
		return fmt.Errorf("look at the rush event: %w", err)
	}
	if touched {
		return errors.New("the rush event already has holds or sales: one rush per fresh stack (run with -fresh)")
	}
	return nil
}

// runK6 runs the rush script in the stack's k6 container, its output
// streamed, and returns the container's peak memory as Docker reports it
// (sampled every 2 s; "" if never read).
func runK6(ctx context.Context, out io.Writer, fans int, summaryPath string) (string, error) {
	// A leftover container of a killed run would block the name.
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", k6Container).Run()
	cmd := exec.CommandContext(ctx, "docker", "compose", "-f", composeFile, "--profile", "k6", "run", "--rm",
		"--name", k6Container,
		"-e", fmt.Sprintf("FANS=%d", fans),
		"-e", "RESULTS="+summaryPath,
		"lt-k6", "run", "--quiet", "/scripts/rush.js")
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

// waitSettled waits until no payment is pending with a checkout page and
// fakepay has no webhook left to send.
func waitSettled(ctx context.Context, pool *pgxpool.Pool, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		var paying, outbox int64
		if err := pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM payments WHERE payment_status = 'pending' AND checkout_url IS NOT NULL),
				(SELECT count(*) FROM fakepay.outbox WHERE status = 'pending')`).Scan(&paying, &outbox); err != nil {
			return fmt.Errorf("look at what is still moving: %w", err)
		}
		if paying == 0 && outbox == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not settled after %s: %d payments still pending with a checkout page, %d webhooks still to send", within, paying, outbox)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// facts are what the database says after the rush.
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
		return f, fmt.Errorf("read the rush's results: %w", err)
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

// Command healthcheck asks one URL and exits 0 when it answers 2xx, 1
// otherwise. It exists for Docker's health checks (docs/api-design.md 7.5,
// H2 A): the image has no shell, curl or wget, so `docker compose` runs
// this instead, e.g. `/app/healthcheck http://127.0.0.1:8081/readyz`.
//
//	healthcheck URL
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// timeout bounds the whole check: Docker runs it every few seconds, and a
// check that hangs is a failed check.
const timeout = 3 * time.Second

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: healthcheck URL")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	err := check(ctx, http.DefaultClient, os.Args[1])
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		os.Exit(1)
	}
}

// check GETs url and returns an error unless the answer is 2xx.
func check(ctx context.Context, client *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Read a little of the body so the connection closes cleanly; the
	// answer itself isn't needed.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s answered %d", url, resp.StatusCode)
	}
	return nil
}

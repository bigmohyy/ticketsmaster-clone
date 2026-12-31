package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCheck(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{"200 is healthy", 200, false},
		{"204 is healthy", 204, false},
		{"503 is unhealthy", 503, true},
		{"404 is unhealthy", 404, true},
		{"301 is unhealthy", 301, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()
			// A client that doesn't follow redirects, so the 301 case is
			// judged on the 301 itself.
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			err := check(context.Background(), client, srv.URL)
			if (err != nil) != tt.wantErr {
				t.Fatalf("check = %v, want error %v", err, tt.wantErr)
			}
		})
	}
}

func TestCheckRefusedConnection(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if err := check(context.Background(), http.DefaultClient, url); err == nil {
		t.Fatal("check of a closed server = nil, want an error")
	}
}

func TestCheckTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := check(ctx, http.DefaultClient, srv.URL); err == nil {
		t.Fatal("check of a hanging server = nil, want an error")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("check took %v, want about the 100ms deadline", took)
	}
}

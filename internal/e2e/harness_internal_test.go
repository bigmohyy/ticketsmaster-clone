package e2e

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"
)

func TestErrorLines(t *testing.T) {
	lines := []string{
		`time=… level=INFO msg="request" status=200`,
		`time=… level=ERROR msg="refund failed" service=worker`,
		`time=… level=WARN msg="slow"`,
		`time=… level=ERROR msg="webhook rejected" code=invalid_signature`,
	}
	got := errorLines(lines, nil)
	if want := []string{lines[1], lines[3]}; !slices.Equal(got, want) {
		t.Errorf("no allowed patterns: got %q, want %q", got, want)
	}
	got = errorLines(lines, []*regexp.Regexp{regexp.MustCompile(`invalid_signature`)})
	if want := []string{lines[1]}; !slices.Equal(got, want) {
		t.Errorf("one allowed: got %q, want %q", got, want)
	}
}

func TestLogBookSplitsLines(t *testing.T) {
	var b logBook
	_, _ = b.Write([]byte("first line\nsecond "))
	if got := b.Lines(); !slices.Equal(got, []string{"first line"}) {
		t.Fatalf("after a partial write: %q", got)
	}
	_, _ = b.Write([]byte("line\nthird\n"))
	if got, want := b.Lines(), []string{"first line", "second line", "third"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestIsLeftover(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	current := templatePrefix + "aaaaaaaaaaaa"
	tests := []struct {
		name string
		want bool
	}{
		{current, false},
		{templatePrefix + "bbbbbbbbbbbb", true},
		{templatePrefix + "bbbbbbbbbbbb_building", true},
		{testDBPrefix + "1799999000_abcd", false}, // 1000 s old
		{testDBPrefix + "1799990000_abcd", true},  // 10,000 s old
		{testDBPrefix + "notanumber_abcd", false}, // not ours to judge
		{"e2e_other", false},
		{"ticketing", false},
	}
	for _, tt := range tests {
		if got := isLeftover(tt.name, current, now); got != tt.want {
			t.Errorf("isLeftover(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestTemplateNameFollowsTheHourAndTheFiles(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{ourMigrations, fakepayMigrations, filepath.Dir(seedFile)} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(ourMigrations+"/1_init.sql", "CREATE TABLE a ();\n")
	write(fakepayMigrations+"/1_init.sql", "CREATE TABLE b ();\n")
	write(seedFile, "INSERT INTO a DEFAULT VALUES;\n")

	at := time.Date(2026, 12, 26, 10, 5, 0, 0, time.UTC)
	name := func(now time.Time) string {
		t.Helper()
		n, err := templateName(root, now)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	base := name(at)
	if base != name(at.Add(50*time.Minute)) {
		t.Error("the same hour gave another name")
	}
	if base == name(at.Add(time.Hour)) {
		t.Error("the next hour gave the same name: the seed's relative dates would go stale")
	}
	write(seedFile, "INSERT INTO a DEFAULT VALUES;\r\n") // a Windows checkout
	if base != name(at) {
		t.Error("CRLF line endings changed the name")
	}
	write(fakepayMigrations+"/2_more.sql", "CREATE TABLE c ();\n")
	if base == name(at) {
		t.Error("a new migration kept the name")
	}
}

func TestRedisDBURL(t *testing.T) {
	got, err := redisDBURL("redis://localhost:6379/0", 7)
	if err != nil || got != "redis://localhost:6379/7" {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := redisDBURL("", 7); err != nil || got != "" {
		t.Errorf("unset: got %q, %v", got, err)
	}
}

// TestClientKeepsSecureCookies checks the reason Client has its own jar:
// the session cookie is Secure, the test servers speak http://, and the
// cookie must still go back; a cookie set to expire is forgotten.
func TestClientKeepsSecureCookies(t *testing.T) {
	var gotCookie, gotOrigin string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie, gotOrigin = r.Header.Get("Cookie"), r.Header.Get("Origin")
		switch r.URL.Path {
		case "/login":
			http.SetCookie(w, &http.Cookie{Name: "__Host-session", Value: "abc", Path: "/", Secure: true, HttpOnly: true})
		case "/logout":
			http.SetCookie(w, &http.Cookie{Name: "__Host-session", Path: "/", Secure: true, MaxAge: -1})
		}
	}))
	defer srv.Close()
	env := &Env{transport: &http.Transport{}}
	c := env.newClient(srv.URL, Origin)

	c.Get(t, "/login")
	c.Get(t, "/me")
	if gotCookie != "__Host-session=abc" {
		t.Errorf("after login, Cookie = %q", gotCookie)
	}
	if gotOrigin != Origin {
		t.Errorf("Origin = %q", gotOrigin)
	}
	c.Get(t, "/logout")
	c.Get(t, "/me")
	if gotCookie != "" {
		t.Errorf("after logout, Cookie = %q", gotCookie)
	}
}

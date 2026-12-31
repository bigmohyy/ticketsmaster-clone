package main

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
)

func TestWriteOutput(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out")
	if err := clearOutput(dir); err != nil {
		t.Fatal(err)
	}
	fans := []fan{{1, fanEmail(1), "cookie-1"}, {2, fanEmail(2), "cookie-2"}}
	c := catalog{layoutID: 7, sectionIDs: []int64{10, 11}, big: eventInfo{EventID: 1, Name: bigEventName}, rush: eventInfo{EventID: 2}}
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	session := auth.Session{ExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(2 * time.Hour)}
	if err := writeOutput(dir, newManifest(now, "pw", sizes{2, 1, 1, 1, 2}, c, session), fans); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(filepath.Join(dir, fansFile))
	if err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(f).ReadAll()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"user_id", "email", "cookie"}, {"1", "fan-000001@loadtest.invalid", "cookie-1"}, {"2", "fan-000002@loadtest.invalid", "cookie-2"}}
	if len(records) != len(want) {
		t.Fatalf("fans.csv = %v, want %v", records, want)
	}
	for i := range want {
		if len(records[i]) != 3 || records[i][0] != want[i][0] || records[i][1] != want[i][1] || records[i][2] != want[i][2] {
			t.Fatalf("fans.csv = %v, want %v", records, want)
		}
	}

	b, err := os.ReadFile(filepath.Join(dir, manifestFile))
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.FansFile != fansFile || m.SessionCookie != auth.SessionCookie || m.Password != "pw" || m.Fans != 2 ||
		m.BigEvent.EventID != 1 || m.RushEvent.EventID != 2 || m.LayoutID != 7 || len(m.SectionIDs) != 2 ||
		!m.SessionsExpireAt.Equal(session.ExpiresAt) || !m.GeneratedAt.Equal(now) {
		t.Errorf("manifest = %+v", m)
	}

	// No temporary file left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("the folder holds %d files, want 2", len(entries))
	}

	// The next generation starts by removing them.
	if err := clearOutput(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{fansFile, manifestFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s after clearOutput: %v, want it gone", name, err)
		}
	}
}

package main

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
)

// The output files, in the -out folder (G7 A).
const (
	manifestFile = "manifest.json"
	fansFile     = "fans.csv"
)

// manifest describes what was generated, for k6 and the smoke check.
type manifest struct {
	GeneratedAt time.Time `json:"generated_at"`
	// Password is every fan's password (the login scenario's).
	Password string `json:"password"`
	Fans     int    `json:"fans"`
	FansFile string `json:"fans_file"`
	// SessionCookie is the cookie's name; fans.csv holds its values.
	SessionCookie string `json:"session_cookie"`
	// SessionsExpireAt is when the first fan's session ends without
	// activity, SessionsAbsoluteExpireAt when it ends at the latest; the
	// others' are the same within the generation's few seconds.
	SessionsExpireAt         time.Time `json:"sessions_expire_at"`
	SessionsAbsoluteExpireAt time.Time `json:"sessions_absolute_expire_at"`
	LayoutID                 int64     `json:"layout_id"`
	SectionIDs               []int64   `json:"section_ids"` // section 1 first
	RowsPerSection           int       `json:"rows_per_section"`
	SeatsPerRow              int       `json:"seats_per_row"`
	BigEvent                 eventInfo `json:"big_event"`
	RushEvent                eventInfo `json:"rush_event"`
}

// newManifest assembles the manifest.
func newManifest(now time.Time, password string, sz sizes, c catalog, sample auth.Session) manifest {
	return manifest{
		GeneratedAt: now.UTC(), Password: password, Fans: sz.fans, FansFile: fansFile,
		SessionCookie:    auth.SessionCookie,
		SessionsExpireAt: sample.ExpiresAt.UTC(), SessionsAbsoluteExpireAt: sample.AbsoluteExpiresAt.UTC(),
		LayoutID: c.layoutID, SectionIDs: c.sectionIDs, RowsPerSection: sz.rows, SeatsPerRow: sz.seatsPerRow,
		BigEvent: c.big, RushEvent: c.rush,
	}
}

// clearOutput creates dir and removes the files a previous generation left
// there, so a failed run never leaves another stack's cookies behind.
func clearOutput(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{manifestFile, fansFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// writeOutput writes fans.csv (user_id,email,cookie) and manifest.json,
// the manifest last: a manifest means both files are complete.
func writeOutput(dir string, m manifest, fans []fan) error {
	err := writeFile(filepath.Join(dir, fansFile), func(f *os.File) error {
		w := csv.NewWriter(f)
		if err := w.Write([]string{"user_id", "email", "cookie"}); err != nil {
			return err
		}
		for _, fn := range fans {
			if err := w.Write([]string{strconv.FormatInt(fn.userID, 10), fn.email, fn.cookie}); err != nil {
				return err
			}
		}
		w.Flush()
		return w.Error()
	})
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, manifestFile), func(f *os.File) error {
		enc := json.NewEncoder(f)
		enc.SetIndent("", "  ")
		return enc.Encode(m)
	})
}

// writeFile writes path through a temporary file renamed into place.
func writeFile(path string, write func(*os.File) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	err = write(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

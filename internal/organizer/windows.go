package organizer

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

const (
	// maxReleaseWindows is the most windows one release has (W5).
	maxReleaseWindows = 20
	// windowStartSlack is how far in the past a window's starts_at may be
	// (W1): a client's clock or a slow request; it is stored as now.
	windowStartSlack = 15 * time.Minute
)

var (
	errWindowNotFound   = apperr.NotFound("window_not_found", "No window of your organization has that ID.")
	errTooManyWindows   = apperr.Conflict("too_many_windows", fmt.Sprintf("A release has at most %d sale windows.", maxReleaseWindows))
	errPresaleCodeTaken = apperr.Conflict("presale_code_taken", "Another release of this event uses that presale code.")
)

// errWindowsOutsideEvent refuses an event change that would leave windows
// ending after the event's new end (W3): the first 100 IDs and how many.
func errWindowsOutsideEvent(ids []int64, total int) error {
	return apperr.Conflict("windows_outside_event",
		"Some sale windows end after the event's new end: delete them or end the event later.").
		WithDetails(map[string]any{"window_ids": ids, "count": total})
}

// presaleCodeInput is what an organizer may type as a presale code, before
// it is upper-cased: ASCII letters, digits and dashes (W2). Checking it
// before upper-casing keeps letters such as "ı" or "ſ" from turning into
// ASCII ones.
var presaleCodeInput = regexp.MustCompile(`^[A-Za-z0-9-]{1,100}$`)

// WindowInput is a new sale window (W1, W2): a nil StartsAt opens it now;
// a nil PresaleCode is a public window.
type WindowInput struct {
	StartsAt    *time.Time
	EndsAt      time.Time
	PresaleCode *string
}

// checkWindow checks a window's own fields (W1 without the event's end,
// W2), each field's problem on its own, and returns them as stored: times
// to microseconds, a start at most windowStartSlack in the past as now
// (nil), the code trimmed and upper-cased.
func checkWindow(in WindowInput, now time.Time) (windowFields, problems) {
	bad := problems{}
	w := windowFields{endsAt: toMicros(in.EndsAt)}
	if in.StartsAt != nil {
		start := toMicros(*in.StartsAt)
		switch {
		case start.Before(now.Add(-windowStartSlack)):
			bad.add("starts_at", "must not be in the past; leave it out to open the window now")
		case start.After(now):
			w.startsAt = &start
		}
	}
	switch {
	case in.EndsAt.IsZero():
		bad.add("ends_at", "is required")
	case !w.endsAt.After(now):
		bad.add("ends_at", "must be in the future")
	case w.startsAt != nil && !w.endsAt.After(*w.startsAt):
		bad.add("ends_at", "must be after starts_at")
	}
	if in.PresaleCode != nil {
		code := strings.TrimSpace(*in.PresaleCode)
		switch {
		case code == "":
			bad.add("presale_code", "must not be blank: leave it out for a public window")
		case !presaleCodeInput.MatchString(code):
			bad.add("presale_code", "must be 1 to 100 letters, digits or dashes")
		default:
			code = strings.ToUpper(code)
			w.presaleCode = &code
		}
	}
	return w, bad
}

// AddWindow adds a sale window to one of the organization's releases
// (6.8, 5a): the event locked FOR SHARE (an event PATCH waits, so the
// window's end is compared with the event's current end), then the release
// FOR NO KEY UPDATE (two adds run one after the other: the cap is exact).
// The code is shown per R9 (role).
func (s *Releases) AddWindow(ctx context.Context, orgID, userID, releaseID int64, in WindowInput, role string) (ReleaseWindow, error) {
	w, bad := checkWindow(in, time.Now())
	if len(bad) > 0 {
		return ReleaseWindow{}, apperr.InvalidFields(bad)
	}
	eventID, err := s.repo.orgReleaseEvent(ctx, orgID, releaseID)
	if err != nil {
		return ReleaseWindow{}, err
	}
	var created ReleaseWindow
	var status string
	var sections []int64
	err = s.repo.inTx(ctx, func(tx *Repository) error {
		ev, err := tx.lockOrgEventForWindow(ctx, orgID, eventID, errReleaseNotFound)
		if err != nil {
			return err
		}
		status = ev.status
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		if w.endsAt.After(ev.endsAt) {
			return apperr.InvalidFields(map[string]string{"ends_at": "must be at or before the event's end (" +
				ev.endsAt.UTC().Format(time.RFC3339) + ")"})
		}
		s.hook(s.hooks.afterWindowEventLock)
		if err := tx.lockReleaseForWindows(ctx, eventID, releaseID, errReleaseNotFound); err != nil {
			return err
		}
		s.hook(s.hooks.afterWindowLock)
		n, err := tx.countReleaseWindows(ctx, releaseID)
		if err != nil {
			return err
		}
		if n >= maxReleaseWindows {
			return errTooManyWindows
		}
		if created, err = tx.insertWindow(ctx, userID, eventID, releaseID, w); err != nil {
			return err
		}
		if status != eventStatusDraft {
			sections, err = tx.releaseSections(ctx, releaseID)
		}
		return err
	})
	if err != nil {
		return ReleaseWindow{}, err
	}
	s.afterChange(ctx, status, eventID, sections)
	if !canSeePresaleCodes(role) {
		created.PresaleCode = nil
	}
	return created, nil
}

// DeleteWindow deletes one of the organization's windows (D13, W4: the
// last one of a published event too); holds already made keep their
// tickets.
func (s *Releases) DeleteWindow(ctx context.Context, orgID, windowID int64) error {
	releaseID, eventID, err := s.repo.orgWindow(ctx, orgID, windowID)
	if err != nil {
		return err
	}
	var status string
	var sections []int64
	err = s.repo.inTx(ctx, func(tx *Repository) error {
		ev, err := tx.lockOrgEventForWindow(ctx, orgID, eventID, errWindowNotFound)
		if err != nil {
			return err
		}
		status = ev.status
		if ev.status == eventStatusCancel {
			return errEventCancelled
		}
		s.hook(s.hooks.afterWindowEventLock)
		// The release FOR NO KEY UPDATE, as an add takes it: two deletes
		// of one window run one after the other (the second finds it
		// gone), and the sections are read under it.
		if err := tx.lockReleaseForWindows(ctx, eventID, releaseID, errWindowNotFound); err != nil {
			return err
		}
		s.hook(s.hooks.afterWindowLock)
		if err := tx.deleteWindow(ctx, releaseID, windowID); err != nil {
			return err
		}
		if status != eventStatusDraft {
			sections, err = tx.releaseSections(ctx, releaseID)
		}
		return err
	})
	if err != nil {
		return err
	}
	s.afterChange(ctx, status, eventID, sections)
	return nil
}

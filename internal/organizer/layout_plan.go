package organizer

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

// The layout body's limits (docs/api-design.md 6.5, decisions D7 and 7).
const (
	maxLayoutSeats    = 100_000
	maxLayoutSections = 1_000
	maxSectionNameLen = 100
	maxRowLabelLen    = 10
	maxSeatNumberLen  = 10
	maxRangeNumber    = 9_999
	maxLayoutNameLen  = 100
	maxImagePathLen   = 500
	// maxReportedProblems bounds the fields listed in one 400: a body of
	// thousands of bad ranges gets the first ones, not a megabyte of errors.
	maxReportedProblems = 20
)

// SectionInput is one section of a layout body: rows given as ranges and
// seats given one by one, both optional (but the section needs a seat).
type SectionInput struct {
	Name  string       `json:"name"`
	Rows  []RangeInput `json:"rows"`
	Seats []SeatInput  `json:"seats"`
}

// RangeInput is seats From to To (both included) of one row, numbered 1, 2,
// 3 ... as text (D7).
type RangeInput struct {
	Row    string `json:"row"`
	From   int    `json:"from"`
	To     int    `json:"to"`
	Rating *int   `json:"rating"`
}

// SeatInput is one seat named explicitly.
type SeatInput struct {
	Row    string `json:"row"`
	Number string `json:"number"`
	Rating *int   `json:"rating"`
}

// plannedSeat is one seat to insert.
type plannedSeat struct {
	Row    string
	Number string
	Rating *int16
}

// plannedSection is one section to insert, with its seats.
type plannedSection struct {
	Name  string
	Seats []plannedSeat
}

func errTooManySeats(n int64) error {
	return apperr.Invalid("too_many_seats",
		fmt.Sprintf("A layout has at most %d seats; these sections add up to %d.", maxLayoutSeats, n))
}

// problems collects field errors, keeping the first maxReportedProblems.
type problems map[string]string

func (p problems) add(field, msg string) {
	if len(p) < maxReportedProblems {
		p[field] = msg
	}
}

// planLayout checks a layout body's sections and expands them into seats,
// in two passes. The first checks every field and adds up the seats in the
// ranges without expanding any, so a small body whose ranges add up to
// millions is refused (too_many_seats) before anything is allocated for
// them. The second expands them, refusing a seat named twice with its
// section, row and number.
func planLayout(sections []SectionInput) ([]plannedSection, error) {
	bad := problems{}
	switch {
	case len(sections) == 0:
		bad.add("sections", "needs at least one section")
	case len(sections) > maxLayoutSections:
		bad.add("sections", fmt.Sprintf("must have at most %d sections", maxLayoutSections))
	}
	if len(bad) > 0 {
		return nil, apperr.InvalidFields(bad)
	}

	// Field paths ("sections[2].rows[5].to") are built only for a problem:
	// a body of thousands of valid ranges allocates nothing per range.
	var total int64
	names := make(map[string]int, len(sections))
	for i, s := range sections {
		if msg := textProblem(s.Name, maxSectionNameLen); msg != "" {
			bad.add(fmt.Sprintf("sections[%d].name", i), msg)
		} else if j, dup := names[s.Name]; dup {
			bad.add(fmt.Sprintf("sections[%d].name", i), fmt.Sprintf("is the same as sections[%d]'s", j))
		} else {
			names[s.Name] = i
		}
		rangeField := func(j int, f string) string { return fmt.Sprintf("sections[%d].rows[%d].%s", i, j, f) }
		seatField := func(j int, f string) string { return fmt.Sprintf("sections[%d].seats[%d].%s", i, j, f) }
		var count int64
		for j, rg := range s.Rows {
			if msg := textProblem(rg.Row, maxRowLabelLen); msg != "" {
				bad.add(rangeField(j, "row"), msg)
			}
			if msg := ratingProblem(rg.Rating); msg != "" {
				bad.add(rangeField(j, "rating"), msg)
			}
			switch {
			case rg.From < 1 || rg.From > maxRangeNumber:
				bad.add(rangeField(j, "from"), fmt.Sprintf("must be from 1 to %d", maxRangeNumber))
			case rg.To < 1 || rg.To > maxRangeNumber:
				bad.add(rangeField(j, "to"), fmt.Sprintf("must be from 1 to %d", maxRangeNumber))
			case rg.From > rg.To:
				bad.add(rangeField(j, "to"), "must not be below from")
			default:
				count += int64(rg.To - rg.From + 1)
			}
		}
		for j, st := range s.Seats {
			if msg := textProblem(st.Row, maxRowLabelLen); msg != "" {
				bad.add(seatField(j, "row"), msg)
			}
			if msg := textProblem(st.Number, maxSeatNumberLen); msg != "" {
				bad.add(seatField(j, "number"), msg)
			}
			if msg := ratingProblem(st.Rating); msg != "" {
				bad.add(seatField(j, "rating"), msg)
			}
		}
		count += int64(len(s.Seats))
		if len(s.Rows) == 0 && len(s.Seats) == 0 {
			bad.add(fmt.Sprintf("sections[%d]", i), "needs at least one seat")
		}
		total += count
	}
	// Too many seats first: the field problems of a body that big don't
	// matter, and it is the one refusal that must come before expanding.
	if total > maxLayoutSeats {
		return nil, errTooManySeats(total)
	}
	if len(bad) > 0 {
		return nil, apperr.InvalidFields(bad)
	}

	// Every field is valid and the total is known to be at most
	// maxLayoutSeats: expand.
	out := make([]plannedSection, len(sections))
	seen := make(map[seatKey]struct{}, total)
	for i, s := range sections {
		ps := plannedSection{Name: s.Name, Seats: make([]plannedSeat, 0, seatsIn(s))}
		for j, rg := range s.Rows {
			for n := rg.From; n <= rg.To; n++ {
				num := strconv.Itoa(n)
				if !markSeat(seen, i, rg.Row, num) {
					bad.add(fmt.Sprintf("sections[%d].rows[%d]", i, j), duplicateSeat(s.Name, rg.Row, num))
					continue
				}
				ps.Seats = append(ps.Seats, plannedSeat{Row: rg.Row, Number: num, Rating: rating16(rg.Rating)})
			}
		}
		for j, st := range s.Seats {
			if !markSeat(seen, i, st.Row, st.Number) {
				bad.add(fmt.Sprintf("sections[%d].seats[%d]", i, j), duplicateSeat(s.Name, st.Row, st.Number))
				continue
			}
			ps.Seats = append(ps.Seats, plannedSeat{Row: st.Row, Number: st.Number, Rating: rating16(st.Rating)})
		}
		out[i] = ps
	}
	if len(bad) > 0 {
		return nil, apperr.InvalidFields(bad)
	}
	return out, nil
}

// seatKey is a seat's place in the layout: section (by index), row, and
// number without its leading zeros (seatNumberKey).
type seatKey struct {
	section     int
	row, number string
}

// markSeat records a seat, or says it was already there. Numbers that
// differ only by leading zeros ("01" and "1") are the same seat (6.5).
func markSeat(seen map[seatKey]struct{}, section int, row, number string) bool {
	k := seatKey{section, row, seatNumberKey(number)}
	if _, dup := seen[k]; dup {
		return false
	}
	seen[k] = struct{}{}
	return true
}

// seatNumberKey is a seat number without its leading zeros: "007", "07"
// and "7" are one seat. All zeros ("0", "00") become "", which no other
// number can (a number is never blank).
func seatNumberKey(n string) string {
	return strings.TrimLeft(n, "0")
}

func duplicateSeat(section, row, number string) string {
	return fmt.Sprintf("names seat %s of row %s in section %s twice", number, row, section)
}

// seatsIn is a checked section's number of seats.
func seatsIn(s SectionInput) int {
	n := len(s.Seats)
	for _, rg := range s.Rows {
		n += rg.To - rg.From + 1
	}
	return n
}

// textProblem says what is wrong with a name, label or number, or "": not
// blank, no outer spaces, no control characters, at most max characters.
func textProblem(s string, max int) string {
	switch {
	case s == "":
		return "is required"
	case s != strings.TrimSpace(s):
		return "must not start or end with spaces"
	case !utf8.ValidString(s):
		return "must be valid UTF-8"
	case hasControl(s):
		return "must not contain control characters"
	case utf8.RuneCountInString(s) > max:
		return fmt.Sprintf("must be at most %d characters", max)
	}
	return ""
}

// hasControl says whether s contains a control character (unicode.IsControl:
// NUL, tabs, line breaks, C1 codes). Postgres refuses NUL in text outright,
// which would be a 500; the others don't belong in a one-line name (6.5).
func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

func ratingProblem(r *int) string {
	if r != nil && (*r < 1 || *r > 5) {
		return "must be from 1 to 5"
	}
	return ""
}

func rating16(r *int) *int16 {
	if r == nil {
		return nil
	}
	v := int16(*r)
	return &v
}

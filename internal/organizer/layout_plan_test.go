package organizer

import (
	"strings"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/apperr"
)

func intp(n int) *int { return &n }

func TestPlanLayoutExpandsRangesAndSeats(t *testing.T) {
	plan, err := planLayout([]SectionInput{
		{Name: "Floor", Rows: []RangeInput{{Row: "A", From: 1, To: 3, Rating: intp(5)}, {Row: "B", From: 9, To: 10}},
			Seats: []SeatInput{{Row: "A", Number: "4a", Rating: intp(2)}}},
		{Name: "Box", Seats: []SeatInput{{Row: "1", Number: "1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 || plan[0].Name != "Floor" || plan[1].Name != "Box" {
		t.Fatalf("plan = %+v", plan)
	}
	var got []string
	for _, s := range plan[0].Seats {
		r := "-"
		if s.Rating != nil {
			r = string(rune('0' + *s.Rating))
		}
		got = append(got, s.Row+s.Number+":"+r)
	}
	if want := "A1:5 A2:5 A3:5 B9:- B10:- A4a:2"; strings.Join(got, " ") != want {
		t.Errorf("seats = %s, want %s", strings.Join(got, " "), want)
	}
	if len(plan[1].Seats) != 1 || plan[1].Seats[0].Number != "1" {
		t.Errorf("box seats = %+v", plan[1].Seats)
	}
}

// fieldsOf returns a validation error's fields, failing if it is another
// error.
func fieldsOf(t *testing.T, err error) map[string]string {
	t.Helper()
	e, ok := apperr.As(err)
	if !ok || e.Kind != apperr.KindInvalid || e.Fields == nil {
		t.Fatalf("err = %v, want field errors", err)
	}
	return e.Fields
}

func TestPlanLayoutRefusals(t *testing.T) {
	long := strings.Repeat("x", 101)
	tests := []struct {
		name     string
		sections []SectionInput
		field    string
		contains string
	}{
		{"no sections", nil, "sections", "at least one section"},
		{"too many sections", make([]SectionInput, maxLayoutSections+1), "sections", "at most 1000"},
		{"blank name", []SectionInput{{Name: "", Seats: []SeatInput{{Row: "A", Number: "1"}}}}, "sections[0].name", "required"},
		{"long name", []SectionInput{{Name: long, Seats: []SeatInput{{Row: "A", Number: "1"}}}}, "sections[0].name", "at most 100"},
		{"outer spaces", []SectionInput{{Name: " S", Seats: []SeatInput{{Row: "A", Number: "1"}}}}, "sections[0].name", "spaces"},
		{"same name twice", []SectionInput{{Name: "S", Seats: []SeatInput{{Row: "A", Number: "1"}}}, {Name: "S", Seats: []SeatInput{{Row: "A", Number: "1"}}}},
			"sections[1].name", "sections[0]"},
		{"no seats", []SectionInput{{Name: "S"}}, "sections[0]", "at least one seat"},
		{"from 0", []SectionInput{{Name: "S", Rows: []RangeInput{{Row: "A", From: 0, To: 3}}}}, "sections[0].rows[0].from", "1 to 9999"},
		{"to 10000", []SectionInput{{Name: "S", Rows: []RangeInput{{Row: "A", From: 1, To: 10000}}}}, "sections[0].rows[0].to", "1 to 9999"},
		{"from above to", []SectionInput{{Name: "S", Rows: []RangeInput{{Row: "A", From: 5, To: 4}}}}, "sections[0].rows[0].to", "below from"},
		{"long row", []SectionInput{{Name: "S", Rows: []RangeInput{{Row: "ABCDEFGHIJK", From: 1, To: 1}}}}, "sections[0].rows[0].row", "at most 10"},
		{"rating 6", []SectionInput{{Name: "S", Rows: []RangeInput{{Row: "A", From: 1, To: 1, Rating: intp(6)}}}}, "sections[0].rows[0].rating", "1 to 5"},
		{"rating 0", []SectionInput{{Name: "S", Seats: []SeatInput{{Row: "A", Number: "1", Rating: intp(0)}}}}, "sections[0].seats[0].rating", "1 to 5"},
		{"blank number", []SectionInput{{Name: "S", Seats: []SeatInput{{Row: "A", Number: ""}}}}, "sections[0].seats[0].number", "required"},
		{"long number", []SectionInput{{Name: "S", Seats: []SeatInput{{Row: "A", Number: "12345678901"}}}}, "sections[0].seats[0].number", "at most 10"},
		{"a seat named by a range and by hand", []SectionInput{{Name: "Floor", Rows: []RangeInput{{Row: "A", From: 1, To: 5}},
			Seats: []SeatInput{{Row: "A", Number: "3"}}}}, "sections[0].seats[0]", "seat 3 of row A in section Floor"},
		{"NUL in a name", []SectionInput{{Name: "S\x00", Seats: []SeatInput{{Row: "A", Number: "1"}}}}, "sections[0].name", "control characters"},
		{"tab in a row", []SectionInput{{Name: "S", Rows: []RangeInput{{Row: "A\tB", From: 1, To: 1}}}}, "sections[0].rows[0].row", "control characters"},
		{"NUL in a number", []SectionInput{{Name: "S", Seats: []SeatInput{{Row: "A", Number: "1\x002"}}}}, "sections[0].seats[0].number", "control characters"},
		{"leading zeros against a range", []SectionInput{{Name: "Floor", Rows: []RangeInput{{Row: "A", From: 1, To: 5}},
			Seats: []SeatInput{{Row: "A", Number: "03"}}}}, "sections[0].seats[0]", "seat 03 of row A in section Floor"},
		{"leading zeros by hand", []SectionInput{{Name: "Floor", Seats: []SeatInput{{Row: "A", Number: "1"}, {Row: "A", Number: "001"}}}},
			"sections[0].seats[1]", "seat 001 of row A in section Floor"},
		{"all zeros", []SectionInput{{Name: "Floor", Seats: []SeatInput{{Row: "A", Number: "0"}, {Row: "A", Number: "00"}}}},
			"sections[0].seats[1]", "seat 00 of row A in section Floor"},
		{"overlapping ranges", []SectionInput{{Name: "Floor", Rows: []RangeInput{{Row: "B", From: 1, To: 5}, {Row: "B", From: 5, To: 6}}}},
			"sections[0].rows[1]", "seat 5 of row B in section Floor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := planLayout(tt.sections)
			fields := fieldsOf(t, err)
			if !strings.Contains(fields[tt.field], tt.contains) {
				t.Errorf("fields = %v, want %s containing %q", fields, tt.field, tt.contains)
			}
		})
	}
}

// A body with many bad fields lists only the first maxReportedProblems.
func TestPlanLayoutReportsAtMostTwentyProblems(t *testing.T) {
	sec := SectionInput{Name: "S"}
	for j := 0; j < 50; j++ {
		sec.Rows = append(sec.Rows, RangeInput{Row: "A", From: 0, To: 1})
	}
	fields := fieldsOf(t, func() error { _, err := planLayout([]SectionInput{sec}); return err }())
	if len(fields) != maxReportedProblems {
		t.Errorf("%d problems reported, want %d", len(fields), maxReportedProblems)
	}
	// The same cap for duplicates, found while expanding.
	dup := SectionInput{Name: "S"}
	for j := 0; j < 50; j++ {
		dup.Seats = append(dup.Seats, SeatInput{Row: "A", Number: "1"})
	}
	fields = fieldsOf(t, func() error { _, err := planLayout([]SectionInput{dup}); return err }())
	if len(fields) != maxReportedProblems {
		t.Errorf("%d duplicates reported, want %d", len(fields), maxReportedProblems)
	}
}

// Seat numbers are compared without their leading zeros, but stored as
// given: "1" and "10" stay two seats, "A01" and "A1" too (the zero isn't
// leading).
func TestPlanLayoutLeadingZerosOnlyMatchLeading(t *testing.T) {
	plan, err := planLayout([]SectionInput{{Name: "S", Seats: []SeatInput{
		{Row: "A", Number: "1"}, {Row: "A", Number: "10"}, {Row: "A", Number: "A01"}, {Row: "A", Number: "A1"}, {Row: "B", Number: "01"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := plan[0].Seats[4].Number; got != "01" {
		t.Errorf("stored number %q, want it as given (01)", got)
	}
}

// The same seat in two sections is two seats.
func TestPlanLayoutSameSeatInTwoSections(t *testing.T) {
	_, err := planLayout([]SectionInput{
		{Name: "A", Seats: []SeatInput{{Row: "1", Number: "1"}}},
		{Name: "B", Seats: []SeatInput{{Row: "1", Number: "1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Exactly 100,000 seats is allowed; one more is too many.
func TestPlanLayoutSeatLimit(t *testing.T) {
	at := []SectionInput{{Name: "S"}}
	for r := 0; r < 10; r++ {
		at[0].Rows = append(at[0].Rows, RangeInput{Row: string(rune('A' + r)), From: 1, To: 9_999})
	}
	at[0].Rows = append(at[0].Rows, RangeInput{Row: "Z", From: 1, To: 10}) // 99,990 + 10
	plan, err := planLayout(at)
	if err != nil || len(plan[0].Seats) != maxLayoutSeats {
		t.Fatalf("exactly 100,000: err = %v", err)
	}
	at[0].Seats = []SeatInput{{Row: "Z", Number: "x"}}
	if _, err := planLayout(at); code(err) != "too_many_seats" {
		t.Errorf("100,001: err = %v, want too_many_seats", err)
	}
}

// A small body whose ranges add up to millions of seats is refused before
// any seat is made: the check allocates almost nothing, however many seats
// the ranges name (6.5, decision 7).
func TestPlanLayoutRefusesMillionsWithoutAllocating(t *testing.T) {
	var sections []SectionInput
	for s := 0; s < 50; s++ {
		sec := SectionInput{Name: "S" + string(rune('A'+s%26)) + string(rune('A'+s/26))}
		for r := 0; r < 20; r++ {
			sec.Rows = append(sec.Rows, RangeInput{Row: string(rune('A' + r)), From: 1, To: 9_999})
		}
		sections = append(sections, sec)
	}
	// 1,000 ranges: about 40 KB of JSON naming 9,999,000 seats.
	_, err := planLayout(sections)
	if code(err) != "too_many_seats" || !strings.Contains(err.Error(), "9999000") {
		t.Fatalf("err = %v, want too_many_seats naming 9999000", err)
	}
	allocs := testing.AllocsPerRun(10, func() { _, _ = planLayout(sections) })
	if allocs > 20 {
		t.Errorf("refusing ~10 million seats made %.0f allocations; want almost none (no seat expanded)", allocs)
	}
}

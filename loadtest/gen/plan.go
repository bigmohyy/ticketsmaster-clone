package main

import (
	"errors"
	"fmt"
)

// sizes is what to generate, from the flags (G4 A, G8 A).
type sizes struct {
	sections    int // sections in the stadium's layout
	rows        int // rows per section
	seatsPerRow int // seats per row
	rushTickets int // tickets of the rush event, the first seats in seat order
	fans        int // fans, each with a session
}

// defaultSizes is a 50,000-seat stadium, 300 rush tickets and 10,000 fans.
var defaultSizes = sizes{sections: 50, rows: 40, seatsPerRow: 25, rushTickets: 300, fans: 10_000}

// Bounds on the flags: enough for any load test here, small enough that a
// typo can't fill the disk.
const (
	maxSections    = 1_000
	maxRows        = 200
	maxSeatsPerRow = 200
	maxSeats       = 200_000
	maxFans        = 1_000_000
)

// seats is the layout's seat count.
func (s sizes) seats() int { return s.sections * s.rows * s.seatsPerRow }

// validate reports every problem together.
func (s sizes) validate() error {
	var errs []error
	check := func(name string, v, lo, hi int) {
		if v < lo || v > hi {
			errs = append(errs, fmt.Errorf("-%s must be between %d and %d, got %d", name, lo, hi, v))
		}
	}
	check("sections", s.sections, 1, maxSections)
	check("rows", s.rows, 1, maxRows)
	check("seats-per-row", s.seatsPerRow, 1, maxSeatsPerRow)
	check("fans", s.fans, 1, maxFans)
	if len(errs) == 0 {
		// Only meaningful once each factor is in range.
		check("sections × rows × seats-per-row", s.seats(), 1, maxSeats)
		check("rush-tickets", s.rushTickets, 1, s.seats())
	}
	return errors.Join(errs...)
}

// tier is a price tier of the big event: one release covering a run of
// sections, numbered from 1 in the order they were created.
type tier struct {
	name         string
	releaseType  string // standard or vip
	priceCents   int64
	firstSection int // inclusive
	lastSection  int // inclusive
}

// tierShape is a tier before it is given its sections: its share of them
// in tenths.
type tierShape struct {
	name        string
	releaseType string
	priceCents  int64
	tenths      int
}

// tierShapes are the big event's tiers, front to back: 10% premium, then
// 30% each. The shares add up to 10.
var tierShapes = []tierShape{
	{"Premium", "vip", 25_000, 1},
	{"Lower Level", "standard", 15_000, 3},
	{"Mezzanine", "standard", 9_000, 3},
	{"Upper Level", "standard", 5_000, 3},
}

// planTiers splits sections into the tiers by their shares, rounding each
// boundary; a tier left with no section is dropped (a layout of fewer than
// four sections).
func planTiers(sections int) []tier {
	var tiers []tier
	cum, first := 0, 1
	for _, shape := range tierShapes {
		cum += shape.tenths
		last := (sections*cum + 5) / 10 // rounded
		if last >= first {
			tiers = append(tiers, tier{name: shape.name, releaseType: shape.releaseType,
				priceCents: shape.priceCents, firstSection: first, lastSection: last})
			first = last + 1
		}
	}
	return tiers
}

package main

import (
	"strings"
	"testing"
)

func TestSizesValidate(t *testing.T) {
	tests := []struct {
		name  string
		sz    sizes
		wants []string // substrings of the error; none: valid
	}{
		{"the defaults", defaultSizes, nil},
		{"the smallest", sizes{1, 1, 1, 1, 1}, nil},
		{"every factor out of range", sizes{0, maxRows + 1, 0, 1, 0},
			[]string{"-sections", "-rows", "-seats-per-row", "-fans"}},
		{"too many seats in all", sizes{maxSections, maxRows, maxSeatsPerRow, 1, 1}, []string{"sections × rows × seats-per-row"}},
		{"more rush tickets than seats", sizes{1, 2, 3, 7, 1}, []string{"-rush-tickets must be between 1 and 6, got 7"}},
		{"no rush tickets", sizes{1, 2, 3, 0, 1}, []string{"-rush-tickets"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.sz.validate()
			if len(tt.wants) == 0 {
				if err != nil {
					t.Fatalf("validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("validate() = nil, want an error")
			}
			for _, want := range tt.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("validate() = %q, want it to mention %q", err, want)
				}
			}
		})
	}
}

func TestPlanTiers(t *testing.T) {
	tests := []struct {
		sections int
		want     [][2]int // each tier's first and last section
	}{
		{50, [][2]int{{1, 5}, {6, 20}, {21, 35}, {36, 50}}},
		{10, [][2]int{{1, 1}, {2, 4}, {5, 7}, {8, 10}}},
		{4, [][2]int{{1, 2}, {3, 3}, {4, 4}}}, // Premium rounds to no section: dropped
		{1, [][2]int{{1, 1}}},
	}
	for _, tt := range tests {
		got := planTiers(tt.sections)
		var ranges [][2]int
		for _, tr := range got {
			ranges = append(ranges, [2]int{tr.firstSection, tr.lastSection})
		}
		if len(ranges) != len(tt.want) {
			t.Errorf("planTiers(%d) = %v, want %v", tt.sections, ranges, tt.want)
			continue
		}
		for i := range ranges {
			if ranges[i] != tt.want[i] {
				t.Errorf("planTiers(%d) = %v, want %v", tt.sections, ranges, tt.want)
				break
			}
		}
	}
}

// Whatever the count, the tiers cover every section once, in order, front
// tiers first, and none is empty.
func TestPlanTiersCoverEverySection(t *testing.T) {
	for sections := 1; sections <= maxSections; sections++ {
		tiers := planTiers(sections)
		next := 1
		lastPrice := int64(1 << 62)
		for _, tr := range tiers {
			if tr.firstSection != next || tr.lastSection < tr.firstSection {
				t.Fatalf("planTiers(%d) = %+v: a gap, an overlap or an empty tier", sections, tiers)
			}
			if tr.priceCents >= lastPrice {
				t.Fatalf("planTiers(%d) = %+v: prices must fall from front to back", sections, tiers)
			}
			next, lastPrice = tr.lastSection+1, tr.priceCents
		}
		if next != sections+1 {
			t.Fatalf("planTiers(%d) = %+v: covers sections up to %d", sections, tiers, next-1)
		}
	}
}

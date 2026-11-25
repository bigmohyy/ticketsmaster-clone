package auth

import (
	"strings"
	"testing"
)

func TestEmailRules(t *testing.T) {
	tests := map[string]struct {
		in, normalized string
		ok             bool
	}{
		"a plain address":              {"fan@example.com", "fan@example.com", true},
		"trimmed and lowercased first": {"  Fan@Example.COM ", "fan@example.com", true},
		"empty":                        {"   ", "", false},
		"no @":                         {"fan.example.com", "fan.example.com", false},
		"a display name":               {"Fan <fan@example.com>", "fan <fan@example.com>", false},
		"two addresses":                {"a@x.com, b@x.com", "a@x.com, b@x.com", false},
		"too long":                     {strings.Repeat("a", 243) + "@example.com", strings.Repeat("a", 243) + "@example.com", false},
		"254 characters":               {strings.Repeat("a", 242) + "@example.com", strings.Repeat("a", 242) + "@example.com", true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := normalizeEmail(tt.in)
			if got != tt.normalized {
				t.Errorf("normalized %q, want %q", got, tt.normalized)
			}
			if problem := emailProblem(got); (problem == "") != tt.ok {
				t.Errorf("problem %q, want ok = %v", problem, tt.ok)
			}
		})
	}
}

func TestNameRules(t *testing.T) {
	tests := map[string]struct {
		name string
		ok   bool
	}{
		"a name":                    {"Mostafa", true},
		"letters of any language":   {"مصطفى", true},
		"100 characters, non-ASCII": {strings.Repeat("é", 100), true},
		"empty":                     {"", false},
		"101 characters":            {strings.Repeat("a", 101), false},
		"a newline":                 {"Fan\nInjected log line", false},
		"a tab":                     {"Fan\tName", false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if problem := nameProblem(tt.name); (problem == "") != tt.ok {
				t.Errorf("problem %q, want ok = %v", problem, tt.ok)
			}
		})
	}
}

func TestNewPasswordRules(t *testing.T) {
	const email, first, last = "mohyfan@example.com", "Mostafa", "Ann"
	tests := map[string]struct {
		password string
		want     string // a word of the problem, "" = accepted
	}{
		"15 characters":               {"correct horse b", ""},
		"14 characters":               {"correct horse ", "at least 15"},
		"128 characters":              {strings.Repeat("ab", 64), ""},
		"129 characters":              {strings.Repeat("ab", 64) + "c", "at most 128"},
		"no composition rules needed": {"all lowercase words here", ""},
		"spaces count":                {"               ", ""},
		// Characters, not bytes: 15 "é" are 30 bytes, and 15 characters.
		"15 two-byte characters": {strings.Repeat("é", 15), ""},
		// Counted after NFKC: 13 letters plus "e" with a combining accent
		// are 15 code points as typed, but 14 characters once normalized.
		"counted after normalizing": {strings.Repeat("a", 13) + "é", "at least 15"},
		"on the blocklist":          {"1q2w3e4r5t6y7u8i9o0p", "too common"},
		"blocklisted, any case":     {"1Q2W3E4R5T6Y7U8I9O0P", "too common"},
		"contains the email":        {"mohyfan@example.com!", "your email"},
		"contains the local part":   {"my name is MohyFan really", "your email"},
		"contains the first name":   {"mostafa goes to concerts", "your name"},
		"contains the site's name":  {"I love TicketsMaster 2026", "site's name"},
		// "Ann" is under 4 characters: not checked, or "planning" would fail.
		"a short name isn't checked": {"planning many concerts", ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			problem := newPasswordProblem(tt.password, email, first, last)
			switch {
			case tt.want == "" && problem != "":
				t.Errorf("refused: %q, want it accepted", problem)
			case tt.want != "" && !strings.Contains(problem, tt.want):
				t.Errorf("problem %q, want one about %q", problem, tt.want)
			}
		})
	}
}

// Own words are compared case-folded, not just lowercased: "Straße" and
// "STRASSE" are the same word (ToLower keeps the ß, so it would miss it).
func TestOwnWordsAreCaseFolded(t *testing.T) {
	if p := newPasswordProblem("i grew up on STRASSE lane", "fan@example.com", "Mostafa", "Straße"); !strings.Contains(p, "your name") {
		t.Errorf("problem %q, want the last name found despite ß vs SS", p)
	}
	if p := newPasswordProblem("i grew up on straße lane", "fan@example.com", "Mostafa", "STRASSE"); !strings.Contains(p, "your name") {
		t.Errorf("problem %q, want the last name found the other way round too", p)
	}
}

// The byte cap comes before normalizing, and leaves room for any 128
// characters: 128 Hangul syllables typed as separate jamo (9 bytes each,
// 1,152 in all) are accepted, since NFKC composes them into 128.
func TestPasswordByteCap(t *testing.T) {
	const email, first, last = "fan@example.com", "Mostafa", "Fan"
	jamo := strings.Repeat("각", 128) // 각 decomposed
	if len(jamo) <= 1024 {
		t.Fatalf("the jamo password is %d bytes; the test needs more than 1 KiB", len(jamo))
	}
	if p := newPasswordProblem(jamo, email, first, last); p != "" {
		t.Errorf("128 decomposed syllables: %q, want accepted", p)
	}
	if p := newPasswordProblem(strings.Repeat("a", maxPasswordBytes+1), email, first, last); p != tooLongProblem {
		t.Errorf("over the byte cap: %q, want %q", p, tooLongProblem)
	}
	// U+FDFA expands to 18 characters under NFKC: a body full of it is what
	// made normalizing expensive. Over the cap, it's refused unnormalized:
	// the answer would be the same after normalizing (far over 128
	// characters), so the proof is that nothing was allocated.
	expanding := strings.Repeat("ﷺ", 300_000) // about 900 KB
	var p string
	if allocs := testing.AllocsPerRun(1, func() { p = newPasswordProblem(expanding, email, first, last) }); allocs != 0 || p != tooLongProblem {
		t.Errorf("an expanding password over the cap: %q with %.0f allocations, want %q with none (not normalized)", p, allocs, tooLongProblem)
	}
}

// The embedded blocklist is loaded: only passwords long enough to pass the
// length rule, case-folded, none of the file's comment lines, and no HTML
// entities left over from the source.
func TestTheBlocklistIsLoaded(t *testing.T) {
	if n := len(commonPasswords); n != 327 {
		t.Fatalf("%d passwords loaded, want the 327 of the filtered list", n)
	}
	for pw := range commonPasswords {
		if strings.HasPrefix(pw, "#") || pw != fold(pw) || len([]rune(pw)) < minPasswordLen || strings.Contains(pw, "&#") {
			t.Errorf("unexpected entry %q", pw)
		}
	}
}

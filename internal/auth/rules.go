package auth

import (
	_ "embed"
	"net/mail"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// The rules for what fans type, agreed 2026-11-22 (docs/api-design.md 3.1).
// Passwords follow NIST SP 800-63B revision 4.
const (
	// minPasswordLen is NIST's minimum when a password is the only login
	// factor. Characters are Unicode code points after NFKC, as NIST
	// counts them: "é" is one character, however it was typed.
	minPasswordLen = 15
	// maxPasswordLen: NIST asks to allow at least 64.
	maxPasswordLen = 128
	// maxPasswordBytes caps a password as sent, in bytes, before anything
	// else looks at it (found in review, 2026-11-24). NFKC can expand some
	// characters 11 times or more, so normalizing a 1 MB body costs about
	// 265 ms of CPU and 66 MiB, and at login it would run inside a hashing
	// slot. 4 KiB is 32 bytes per allowed character: enough for any 128
	// characters however they are typed (Hangul typed as separate jamo
	// takes 9 bytes per character, so 1 KiB wouldn't be), and normalizing
	// 4 KiB costs about 1 ms, against a hash's 25.
	maxPasswordBytes = 4096
	// maxEmailLen is the longest address SMTP allows.
	maxEmailLen = 254
	maxNameLen  = 100
	// minOwnWordLen: shorter names and email local parts aren't checked
	// inside passwords, or a name like "Ann" would refuse "planning".
	minOwnWordLen = 4
	// siteName may not appear in a password either.
	siteName = "ticketsmaster"
)

// commonPasswordsFile is the blocklist: see its header for where it comes
// from and how it was filtered.
//
//go:embed common_passwords.txt
var commonPasswordsFile string

// commonPasswords holds the blocklist, case-folded (see fold).
var commonPasswords = parseCommonPasswords(commonPasswordsFile)

func parseCommonPasswords(file string) map[string]struct{} {
	set := map[string]struct{}{}
	for line := range strings.Lines(file) {
		line = strings.TrimRight(line, "\r\n")
		if line != "" && !strings.HasPrefix(line, "#") {
			set[fold(line)] = struct{}{}
		}
	}
	return set
}

// fold is Unicode case folding, for comparing text without caring about
// case: unlike ToLower, it also matches "Straße" with "STRASSE" (ß folds
// to "ss"). A new Caser each call: a Caser isn't safe for concurrent use.
func fold(s string) string {
	return cases.Fold().String(s)
}

// passwordTooLong reports whether a password is over maxPasswordBytes as
// sent. It is checked before normalizing, which is where the cost is.
func passwordTooLong(password string) bool {
	return len(password) > maxPasswordBytes
}

// tooLongProblem is the answer for a password over maxPasswordBytes. Such a
// password can't be within 128 characters, the rule fans are told.
const tooLongProblem = "must be at most 128 characters"

// normalizeEmail trims and lowercases an email, as it is stored (the
// schema refuses anything not lowercased), so Fan@X.com and fan@x.com are
// one account. Both the request validation and the service run it (twice
// is harmless): the service must not depend on its caller for the account
// it looks up or the lockout key it counts. It stays ToLower, not fold:
// the stored form must match the schema's own lower() check.
func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// emailProblem explains what is wrong with a normalized email, or returns
// "" if it is fine: present, at most 254 characters, and a plain address
// (no display name like "Fan <fan@example.com>").
func emailProblem(email string) string {
	switch {
	case email == "":
		return "is required"
	case len(email) > maxEmailLen:
		return "must be at most 254 characters"
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Name != "" || addr.Address != email {
		return "must be an email address, like fan@example.com"
	}
	return ""
}

// nameProblem explains what is wrong with a trimmed name, or returns "".
// Control characters (newlines, tabs, ...) are refused: names end up in
// logs and, later, emails.
func nameProblem(name string) string {
	switch {
	case name == "":
		return "is required"
	case utf8.RuneCountInString(name) > maxNameLen:
		return "must be at most 100 characters"
	case strings.ContainsFunc(name, unicode.IsControl):
		return "must not contain control characters"
	}
	return ""
}

// newPasswordProblem explains what is wrong with a password chosen at
// signup or on a password change, or returns "". There are no composition
// rules ("a digit, a symbol"): NIST forbids them, because people meet them
// with predictable patterns. Instead the password must be long, not a
// known leaked one, and not built from the account's own words.
//
// A login never runs this: a password chosen before a rule changed must
// keep working, and refusing it would tell a guesser what the rules are.
func newPasswordProblem(password, email, firstName, lastName string) string {
	if passwordTooLong(password) {
		return tooLongProblem
	}
	normalized := norm.NFKC.String(password)
	switch n := utf8.RuneCountInString(normalized); {
	case n < minPasswordLen:
		return "must be at least 15 characters"
	case n > maxPasswordLen:
		return tooLongProblem
	}
	folded := fold(normalized)
	if _, common := commonPasswords[folded]; common {
		return "is too common: it is on lists of leaked passwords"
	}
	for _, word := range ownWords(email, firstName, lastName) {
		if strings.Contains(folded, word) {
			return "must not contain your email, your name or the site's name"
		}
	}
	return ""
}

// ownWords are the words a password may not contain (decided 2026-11-24):
// the email, its local part and the names (each only if at least
// minOwnWordLen characters), and the site's name, all case-folded.
func ownWords(email, firstName, lastName string) []string {
	words := []string{siteName}
	add := func(w string) {
		w = fold(norm.NFKC.String(strings.TrimSpace(w)))
		if utf8.RuneCountInString(w) >= minOwnWordLen {
			words = append(words, w)
		}
	}
	add(email)
	if local, _, found := strings.Cut(email, "@"); found {
		add(local)
	}
	add(firstName)
	add(lastName)
	return words
}

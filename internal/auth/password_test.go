package auth

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// cheapParams make test hashes fast (64 KiB, 1 pass). Tests that need the
// real cost use NewPasswordHasher.
var cheapParams = argon2Params{memory: 64, time: 1, threads: 1, saltLen: 16, keyLen: 32}

func newCheapHasher(concurrency int) *PasswordHasher {
	return newPasswordHasher(cheapParams, concurrency)
}

// Made by the reference C implementation of argon2 (the argon2 tool, in
// Docker: printf '%s' 'correct horse battery staple' | argon2 <salt> -id
// -t 2 -k 19456 -p 1 -l 32 -e). Our Check accepting them proves we write and
// read the standard format, not just a format of our own: the hashes would
// survive a move to another library or language.
const (
	referencePassword = "correct horse battery staple"
	// The current settings.
	referenceHash = "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$QKHrg5tayLGcN+Y0HVPNaBqykOVLUxlMkZycXE1uWRM"
	// Older settings (-t 3 -k 12288, another of OWASP's options).
	referenceOldHash = "$argon2id$v=19$m=12288,t=3,p=1$b2xkc2FsdG9sZHNhbHQxMg$PI/l+m6BDPrI6aKQ0gMLFZzhkXJgbmXS2fVOu1PIoFM"
)

func TestCheckAcceptsTheReferenceImplementationsHashes(t *testing.T) {
	h := NewPasswordHasher(2)
	tests := []struct {
		name            string
		hash            string
		wantNeedsRehash bool
	}{
		{"current settings", referenceHash, false},
		{"older settings", referenceOldHash, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, needsRehash, err := h.Check(referencePassword, tt.hash)
			if err != nil || !ok || needsRehash != tt.wantNeedsRehash {
				t.Errorf("Check = ok %v, needsRehash %v, %v; want ok, needsRehash %v", ok, needsRehash, err, tt.wantNeedsRehash)
			}
			if ok, _, _ := h.Check("correct horse battery stapler", tt.hash); ok {
				t.Error("a different password matched")
			}
		})
	}
}

func TestHashWritesTheCurrentSettings(t *testing.T) {
	h := NewPasswordHasher(2)
	encoded, err := h.Hash(referencePassword)
	if err != nil {
		t.Fatal(err)
	}
	if want := "$argon2id$v=19$m=19456,t=2,p=1$"; !strings.HasPrefix(encoded, want) {
		t.Errorf("hash %q, want it to start with %q (OWASP's settings)", encoded, want)
	}
	if ok, needsRehash, err := h.Check(referencePassword, encoded); err != nil || !ok || needsRehash {
		t.Errorf("Check of a fresh hash = ok %v, needsRehash %v, %v; want ok, no re-hash", ok, needsRehash, err)
	}
}

// Every hash gets its own random salt, so two fans with the same password
// have different hashes, and a leaked table shows nothing about who shares
// a password.
func TestHashSaltsEveryHash(t *testing.T) {
	h := newCheapHasher(2)
	a, _ := h.Hash("the same password twice")
	b, _ := h.Hash("the same password twice")
	if a == b {
		t.Error("two hashes of the same password are equal")
	}
}

func TestCheckRefusesAWrongPassword(t *testing.T) {
	h := newCheapHasher(2)
	encoded, _ := h.Hash("the right password")
	for _, wrong := range []string{"the wrong password", "", "the right password ", "The right password"} {
		if ok, needsRehash, err := h.Check(wrong, encoded); ok || needsRehash || err != nil {
			t.Errorf("Check(%q) = ok %v, needsRehash %v, %v; want a plain no", wrong, ok, needsRehash, err)
		}
	}
}

// The same password can reach us in different Unicode forms: an "é" as one
// character or as "e" plus a combining accent, full-width letters from an
// Asian keyboard. NFKC makes them one password.
func TestCheckNormalizesUnicode(t *testing.T) {
	h := newCheapHasher(2)
	tests := []struct{ name, stored, typed string }{
		{"composed vs decomposed accent", "café au lait every morning", "café au lait every morning"},
		{"full-width letters", "ticket queue champion", "ｔｉｃｋｅｔ ｑｕｅｕｅ ｃｈａｍｐｉｏｎ"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded, _ := h.Hash(tt.stored)
			if ok, _, err := h.Check(tt.typed, encoded); err != nil || !ok {
				t.Errorf("Check of the other form = %v, %v; want a match", ok, err)
			}
		})
	}
}

// A hash made with other settings still checks, and says it needs a
// re-hash, but only when the password is right.
func TestCheckSaysWhenToRehash(t *testing.T) {
	old := newPasswordHasher(argon2Params{memory: 32, time: 2, threads: 1, saltLen: 16, keyLen: 32}, 2)
	current := newCheapHasher(2)
	encoded, _ := old.Hash("a password from long ago")

	if ok, needsRehash, err := current.Check("a password from long ago", encoded); err != nil || !ok || !needsRehash {
		t.Errorf("right password, old settings = ok %v, needsRehash %v, %v; want ok and needsRehash", ok, needsRehash, err)
	}
	if ok, needsRehash, _ := current.Check("not the password", encoded); ok || needsRehash {
		t.Errorf("wrong password, old settings = ok %v, needsRehash %v; want neither", ok, needsRehash)
	}
}

// A stored hash that isn't exactly our format is an error, never a "wrong
// password": it means a bug or corrupted data. Settings beyond the limits
// are refused before any hashing, so a planted hash can't make one check
// use a gigabyte of memory.
func TestCheckRefusesMalformedHashes(t *testing.T) {
	const salt, key = "c2FsdHNhbHRzYWx0c2FsdA", "QKHrg5tayLGcN+Y0HVPNaBqykOVLUxlMkZycXE1uWRM"
	tests := map[string]string{
		"empty":                    "",
		"not a hash":               "hunter2",
		"bcrypt":                   "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy",
		"argon2i, not argon2id":    "$argon2i$v=19$m=19456,t=2,p=1$" + salt + "$" + key,
		"an older argon2 version":  "$argon2id$v=16$m=19456,t=2,p=1$" + salt + "$" + key,
		"a part missing":           "$argon2id$v=19$m=19456,t=2,p=1$" + salt,
		"a part too many":          "$argon2id$v=19$m=19456,t=2,p=1$" + salt + "$" + key + "$",
		"settings out of order":    "$argon2id$v=19$t=2,m=19456,p=1$" + salt + "$" + key,
		"an extra setting":         "$argon2id$v=19$m=19456,t=2,p=1,x=1$" + salt + "$" + key,
		"a negative setting":       "$argon2id$v=19$m=-1,t=2,p=1$" + salt + "$" + key,
		"zero passes":              "$argon2id$v=19$m=19456,t=0,p=1$" + salt + "$" + key,
		"zero threads":             "$argon2id$v=19$m=19456,t=2,p=0$" + salt + "$" + key,
		"2 GiB of memory":          "$argon2id$v=19$m=2097152,t=2,p=1$" + salt + "$" + key,
		"too many passes":          "$argon2id$v=19$m=19456,t=1000,p=1$" + salt + "$" + key,
		"too many threads":         "$argon2id$v=19$m=19456,t=2,p=64$" + salt + "$" + key,
		"less than 8 KiB a thread": "$argon2id$v=19$m=8,t=2,p=2$" + salt + "$" + key,
		"salt not base64":          "$argon2id$v=19$m=19456,t=2,p=1$not*base64$" + key,
		"salt with padding":        "$argon2id$v=19$m=19456,t=2,p=1$" + salt + "==$" + key,
		"salt too short":           "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$" + key,
		"key too short":            "$argon2id$v=19$m=19456,t=2,p=1$" + salt + "$a2V5",
		"a leading zero":           "$argon2id$v=19$m=019456,t=2,p=1$" + salt + "$" + key,
		"a line break in the salt": "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNh\nbHRzYWx0c2FsdA$" + key,
	}
	h := newCheapHasher(2)
	for name, encoded := range tests {
		t.Run(name, func(t *testing.T) {
			ok, _, err := h.Check("any password", encoded)
			if ok || !errors.Is(err, errMalformedHash) {
				t.Errorf("Check = ok %v, %v; want errMalformedHash", ok, err)
			}
			if encoded != "" && strings.Contains(err.Error(), encoded) {
				t.Errorf("the error repeats the stored hash: %v", err)
			}
		})
	}
}

// When every slot is taken, hashing answers ErrHasherBusy at once instead
// of queueing: the login then answers 429 server_busy.
func TestHasherIsBusyWhenEverySlotIsTaken(t *testing.T) {
	h := newCheapHasher(1)
	encoded, _ := h.Hash("a password")

	release, err := h.acquire() // the one slot, as if a login were hashing
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]func() error{
		"Hash":           func() error { _, err := h.Hash("a password"); return err },
		"Check":          func() error { _, _, err := h.Check("a password", encoded); return err },
		"CheckNoAccount": func() error { return h.CheckNoAccount("a password") },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrHasherBusy) {
			t.Errorf("%s while busy: %v, want ErrHasherBusy", name, err)
		}
	}

	release() // the login finished
	for name, call := range calls {
		if err := call(); err != nil {
			t.Errorf("%s after the slot was freed: %v", name, err)
		}
	}
}

// A malformed hash is refused before taking a slot, so it can't use one up.
func TestMalformedHashTakesNoSlot(t *testing.T) {
	h := newCheapHasher(1)
	release, _ := h.acquire()
	defer release()
	if _, _, err := h.Check("x", "garbage"); !errors.Is(err, errMalformedHash) {
		t.Errorf("err = %v, want errMalformedHash even while busy", err)
	}
}

// A login with an unknown email does the same work as a real one, and
// never succeeds.
func TestCheckNoAccountNeverMatches(t *testing.T) {
	h := newCheapHasher(1)
	for _, pw := range []string{"", "a password", h.dummy} {
		if err := h.CheckNoAccount(pw); err != nil {
			t.Errorf("CheckNoAccount(%q) = %v, want nil", pw, err)
		}
	}
	// The dummy really is a hash with the current settings, so checking
	// against it costs what a real check costs.
	if _, needsRehash, err := h.Check("anything", h.dummy); err != nil || needsRehash {
		t.Errorf("the dummy: needsRehash %v, %v; want a valid hash with the current settings", needsRehash, err)
	}
}

// Many logins at once: each either hashes or is told the server is busy,
// nothing else. (No more than the limit can hash at once by construction:
// a slot is a place in a channel of that capacity.) Run with -race.
func TestHasherUnderConcurrency(t *testing.T) {
	const limit = 3
	h := newCheapHasher(limit)
	var hashed, busy atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			switch _, err := h.Hash("a password"); {
			case err == nil:
				hashed.Add(1)
			case errors.Is(err, ErrHasherBusy):
				busy.Add(1)
			default:
				t.Errorf("Hash: %v", err)
			}
		})
	}
	wg.Wait()
	// The first call always finds a free slot.
	if hashed.Load()+busy.Load() != 50 || hashed.Load() < 1 {
		t.Errorf("%d hashed, %d busy; want 50 in total, at least one hashed", hashed.Load(), busy.Load())
	}
}

// BenchmarkCheck measures one login's password check with the real
// settings, alone: go test -bench Check -run '^$' ./internal/auth
func BenchmarkCheck(b *testing.B) {
	h := NewPasswordHasher(1)
	for b.Loop() {
		if _, _, err := h.Check(referencePassword, referenceHash); err != nil {
			b.Fatal(err)
		}
	}
}

// The limit is exactly concurrency: that many hashes at once, not one more,
// and a freed slot is usable again at once.
func TestHasherAllowsExactlyTheLimitAtOnce(t *testing.T) {
	const limit = 3
	h := newCheapHasher(limit)
	var releases []func()
	for i := range limit {
		release, err := h.acquire()
		if err != nil {
			t.Fatalf("slot %d of %d: %v", i+1, limit, err)
		}
		releases = append(releases, release)
	}
	if _, err := h.acquire(); !errors.Is(err, ErrHasherBusy) {
		t.Errorf("slot %d: %v, want ErrHasherBusy", limit+1, err)
	}
	releases[0]()
	if _, err := h.acquire(); err != nil {
		t.Errorf("after one hash finished: %v, want a free slot", err)
	}
}

// Every setting stored in the hash counts: a different key or salt length
// alone also asks for a re-hash.
func TestCheckAsksForARehashWhenOnlyALengthDiffers(t *testing.T) {
	current := newCheapHasher(2)
	tests := map[string]argon2Params{
		"a shorter key":  {memory: 64, time: 1, threads: 1, saltLen: 16, keyLen: 16},
		"a shorter salt": {memory: 64, time: 1, threads: 1, saltLen: 8, keyLen: 32},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			encoded, _ := newPasswordHasher(params, 2).Hash("same settings otherwise")
			if ok, needsRehash, err := current.Check("same settings otherwise", encoded); err != nil || !ok || !needsRehash {
				t.Errorf("Check = ok %v, needsRehash %v, %v; want ok and needsRehash", ok, needsRehash, err)
			}
		})
	}
}

// The limits are inclusive: settings exactly at them are read. (Only read:
// actually hashing with 1 GiB would make the test slow.) One step past
// each limit is refused by TestCheckRefusesMalformedHashes.
func TestDecodeHashAcceptsSettingsAtTheLimits(t *testing.T) {
	b64 := func(n int) string { return base64.RawStdEncoding.EncodeToString(make([]byte, n)) }
	tests := map[string]struct {
		encoded string
		want    argon2Params
	}{
		"the highest": {
			fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", maxMemory, maxTime, maxThreads, b64(maxSaltLen), b64(maxKeyLen)),
			argon2Params{memory: maxMemory, time: maxTime, threads: maxThreads, saltLen: maxSaltLen, keyLen: maxKeyLen},
		},
		"the lowest": {
			fmt.Sprintf("$argon2id$v=19$m=8,t=1,p=1$%s$%s", b64(minSaltLen), b64(minKeyLen)),
			argon2Params{memory: 8, time: 1, threads: 1, saltLen: minSaltLen, keyLen: minKeyLen},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, _, _, err := decodeHash(tt.encoded)
			if err != nil || got != tt.want {
				t.Errorf("decodeHash = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

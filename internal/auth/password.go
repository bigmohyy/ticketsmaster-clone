// Package auth is fan accounts and sessions: signup, login, logout, /me,
// and the middleware that finds the logged-in fan. The design is in
// docs/api-design.md → "Decided: fan auth" and "Step 3 design".
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/crypto/argon2"
	"golang.org/x/text/unicode/norm"
)

// argon2Params are the settings of one argon2id hash. They are stored in
// the hash itself, so a hash made with older settings can still be
// checked, and recognized as old (see PasswordHasher.Check).
type argon2Params struct {
	memory  uint32 // KiB
	time    uint32 // passes over the memory
	threads uint8
	saltLen uint32 // bytes
	keyLen  uint32 // bytes
}

// currentParams are OWASP's recommended argon2id settings (decided
// 2026-11-22): 19 MiB, 2 passes, 1 thread. Every new hash uses them. When
// they are raised one day, each fan's hash is upgraded at their next login.
var currentParams = argon2Params{memory: 19 * 1024, time: 2, threads: 1, saltLen: 16, keyLen: 32}

// Limits on the settings read from a stored hash. Our own hashes are far
// inside them; they only keep a corrupted or planted hash from making one
// check use gigabytes of memory or run for minutes.
const (
	maxMemory  = 1 << 20 // KiB, 1 GiB
	maxTime    = 16
	maxThreads = 16
	minSaltLen = 8
	maxSaltLen = 64
	minKeyLen  = 16
	maxKeyLen  = 64
)

// ErrHasherBusy means every hashing slot is in use. The caller answers
// 429 server_busy with Retry-After: 1 (decided 2026-11-22) instead of
// waiting: each hash holds 19 MiB, so a queue of waiting logins would pile
// up memory exactly when the server is most loaded.
var ErrHasherBusy = errors.New("auth: too many password hashes at once")

// errMalformedHash means a stored hash couldn't be read. It never contains
// the hash itself: errors end up in logs.
var errMalformedHash = errors.New("auth: malformed password hash")

// PasswordHasher hashes and checks passwords with argon2id, at most
// concurrency at a time.
//
// Passwords are normalized to Unicode NFKC first (NIST SP 800-63B rev 4,
// decided 2026-11-22), so the same password typed on different devices,
// which may encode "é" as one character or as "e" plus an accent, gives
// the same hash. Normalization is part of every hash ever stored: it must
// never change.
type PasswordHasher struct {
	params argon2Params
	slots  chan struct{} // one token per hash running now
	dummy  string        // see CheckNoAccount
	// compared counts the passwords Check has compared (CheckNoAccount's
	// included): what the lockout tests count, since a lockout's job is
	// to bound exactly this.
	compared atomic.Int64
}

// NewPasswordHasher returns a hasher that runs at most concurrency hashes
// at once (PASSWORD_HASH_CONCURRENCY, default the number of CPUs). Values
// below 1 mean 1. It computes one hash right away (CheckNoAccount's dummy),
// which takes about as long as a login's check.
func NewPasswordHasher(concurrency int) *PasswordHasher {
	return newPasswordHasher(currentParams, concurrency)
}

func newPasswordHasher(params argon2Params, concurrency int) *PasswordHasher {
	h := &PasswordHasher{params: params, slots: make(chan struct{}, max(concurrency, 1))}
	// The dummy is a hash, with the current settings, of a random password
	// nobody knows and that is never stored, so no password matches it.
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	h.dummy, _ = h.Hash(string(secret)) // the slots are all free: never busy here
	return h
}

// Hash returns password's hash in the standard encoded form, e.g.
//
//	$argon2id$v=19$m=19456,t=2,p=1$<salt>$<key>
//
// with a new random salt each time, so two fans with the same password get
// different hashes. It returns ErrHasherBusy when every slot is in use.
func (h *PasswordHasher) Hash(password string) (string, error) {
	release, err := h.acquire()
	if err != nil {
		return "", err
	}
	defer release()

	salt := make([]byte, h.params.saltLen)
	_, _ = rand.Read(salt) // never fails (crypto/rand, Go 1.24+)
	key := argon2.IDKey([]byte(norm.NFKC.String(password)), salt,
		h.params.time, h.params.memory, h.params.threads, h.params.keyLen)
	return encodeHash(h.params, salt, key), nil
}

// Check reports whether password matches encoded, a hash made by Hash
// (with these settings or older ones). needsRehash is true when it matches
// but was made with settings other than the current ones: the login should
// then store a fresh hash (RehashUserPassword). An error means the stored
// hash is unreadable (a bug, or corrupted data) or ErrHasherBusy; it never
// means a wrong password.
func (h *PasswordHasher) Check(password, encoded string) (ok, needsRehash bool, err error) {
	params, salt, key, err := decodeHash(encoded)
	if err != nil {
		return false, false, err
	}
	release, err := h.acquire()
	if err != nil {
		return false, false, err
	}
	defer release()

	h.compared.Add(1)
	got := argon2.IDKey([]byte(norm.NFKC.String(password)), salt,
		params.time, params.memory, params.threads, params.keyLen)
	// Constant time: how long the comparison takes says nothing about how
	// many leading bytes matched.
	if subtle.ConstantTimeCompare(got, key) != 1 {
		return false, false, nil
	}
	return true, params != h.params, nil
}

// CheckNoAccount does the work of a Check for a login whose email has no
// account, and always fails. Without it, such a login would answer at once
// while a real one takes a hash's time, and the difference would tell an
// attacker which emails have accounts. It returns only ErrHasherBusy, or
// nil; the login answers 401 invalid_credentials either way.
func (h *PasswordHasher) CheckNoAccount(password string) error {
	_, _, err := h.Check(password, h.dummy)
	return err
}

// acquire takes a hashing slot if one is free, and returns its release.
func (h *PasswordHasher) acquire() (release func(), err error) {
	select {
	case h.slots <- struct{}{}:
		return func() { <-h.slots }, nil
	default:
		return nil, ErrHasherBusy
	}
}

// encodeHash writes the standard PHC string format, which other argon2
// libraries read too: base64 without padding for the salt and the key.
func encodeHash(p argon2Params, salt, key []byte) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version,
		p.memory, p.time, p.threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

// decodeHash reads a string written by encodeHash. It is strict: anything
// else, including settings outside the limits above, is errMalformedHash,
// so exactly one string stands for each hash.
func decodeHash(encoded string) (p argon2Params, salt, key []byte, err error) {
	// Go's base64 decoder skips line breaks, even in strict mode; encodeHash
	// never writes any.
	if strings.ContainsAny(encoded, "\r\n") {
		return p, nil, nil, errMalformedHash
	}
	parts := strings.Split(encoded, "$")
	// "", "argon2id", "v=19", "m=..,t=..,p=..", salt, key
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" ||
		parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return p, nil, nil, errMalformedHash
	}

	settings := strings.Split(parts[3], ",")
	if len(settings) != 3 {
		return p, nil, nil, errMalformedHash
	}
	memory, err1 := parseSetting(settings[0], "m=", maxMemory)
	time, err2 := parseSetting(settings[1], "t=", maxTime)
	threads, err3 := parseSetting(settings[2], "p=", maxThreads)
	if err1 != nil || err2 != nil || err3 != nil || memory < 8*threads {
		return p, nil, nil, errMalformedHash // argon2 needs 8 KiB per thread
	}

	b64 := base64.RawStdEncoding.Strict()
	salt, err = b64.DecodeString(parts[4])
	if err != nil || len(salt) < minSaltLen || len(salt) > maxSaltLen {
		return p, nil, nil, errMalformedHash
	}
	key, err = b64.DecodeString(parts[5])
	if err != nil || len(key) < minKeyLen || len(key) > maxKeyLen {
		return p, nil, nil, errMalformedHash
	}

	p = argon2Params{memory: memory, time: time, threads: uint8(threads),
		saltLen: uint32(len(salt)), keyLen: uint32(len(key))}
	return p, salt, key, nil
}

// parseSetting reads "name=value" with 1 <= value <= limit, written as
// encodeHash writes it: no sign, no leading zeros.
func parseSetting(s, name string, limit uint32) (uint32, error) {
	digits, found := strings.CutPrefix(s, name)
	if !found || strings.HasPrefix(digits, "0") {
		return 0, errMalformedHash
	}
	v, err := strconv.ParseUint(digits, 10, 32)
	if err != nil || v < 1 || v > uint64(limit) {
		return 0, errMalformedHash
	}
	return uint32(v), nil
}

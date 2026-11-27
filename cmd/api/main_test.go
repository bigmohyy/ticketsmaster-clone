package main

import (
	"net/netip"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/auth"
)

// Production refuses to start without a login challenge provider (decided
// 2026-11-27, after review): without one, a fan over the login ceiling could
// never log in. Elsewhere the dev verifier is used.
func TestLoginChallenges(t *testing.T) {
	if v, err := loginChallenges("production"); err == nil || v != nil {
		t.Errorf("production: %v, %v; want an error and no verifier", v, err)
	}
	for _, env := range []string{"development", "test"} {
		v, err := loginChallenges(env)
		if err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		if ok, _ := v.Verify(t.Context(), auth.DevChallengeToken, netip.Addr{}); !ok {
			t.Errorf("%s: the dev token was refused; want the dev verifier", env)
		}
	}
}

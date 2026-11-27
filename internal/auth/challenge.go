package auth

import (
	"context"
	"crypto/subtle"
	"net/netip"
)

// DevChallengeToken is the only challenge token DevChallenges accepts.
const DevChallengeToken = "dev-challenge-passed"

// DevChallenges is a ChallengeVerifier for development and tests: it
// accepts exactly DevChallengeToken, with no network call, so the
// challenge flow can be tried with Postman or curl. main uses it only
// outside production; in production a real provider checks the tokens.
type DevChallenges struct{}

// Verify reports whether token is DevChallengeToken.
func (DevChallenges) Verify(_ context.Context, token string, _ netip.Addr) (bool, error) {
	return subtle.ConstantTimeCompare([]byte(token), []byte(DevChallengeToken)) == 1, nil
}

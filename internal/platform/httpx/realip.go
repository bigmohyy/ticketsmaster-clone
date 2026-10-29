package httpx

import (
	"net/http"
	"net/netip"
	"strings"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// RealIP is middleware that works out the client's IP address and stores it
// in the request context (read it with reqctx.ClientIP).
//
// The connection's own address (r.RemoteAddr) can't be faked, but behind a
// proxy it is the proxy's address. Proxies report the client in the
// X-Forwarded-For header, which anyone can also send, so it is only read
// when the request really comes from one of trustedProxies:
//
//   - RemoteAddr is not a trusted proxy: the client is RemoteAddr, and
//     X-Forwarded-For is ignored.
//   - RemoteAddr is a trusted proxy: X-Forwarded-For is read from the right,
//     skipping our own proxies. The first address that isn't ours is the
//     client. Everything to its left was written by the client and is
//     ignored, so a faked header changes nothing.
//
// With no trusted proxies (development, or no proxy in front), the client is
// always RemoteAddr.
//
// It must run before logging and rate limiting, which both use the IP.
func RealIP(trustedProxies []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if ip, ok := clientIP(r, trustedProxies); ok {
				r = r.WithContext(reqctx.WithClientIP(r.Context(), ip))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// clientIP applies the rules described on RealIP. ok is false only if
// RemoteAddr itself can't be parsed, which a real server never produces.
func clientIP(r *http.Request, trusted []netip.Prefix) (netip.Addr, bool) {
	remote, ok := parseRemoteAddr(r.RemoteAddr)
	if !ok {
		return netip.Addr{}, false
	}
	if !isTrusted(remote, trusted) {
		return remote, true
	}

	// The request came through our proxy. Walk X-Forwarded-For from the
	// right. A request can carry the header more than once; together they
	// form one list, in order.
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")

	client := remote // the closest address we know is genuine so far
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			// A malformed entry: nothing to its left can be trusted, so
			// stop at the last genuine address.
			break
		}
		hop = hop.Unmap()
		client = hop
		if !isTrusted(hop, trusted) {
			break // the first address that isn't one of our proxies
		}
	}
	return client, true
}

// parseRemoteAddr extracts the IP from RemoteAddr ("203.0.113.7:51000" or
// "[2001:db8::1]:51000"). IPv4 addresses written in IPv6 form
// ("::ffff:203.0.113.7") are turned back into plain IPv4.
func parseRemoteAddr(remoteAddr string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(remoteAddr); err == nil {
		return ap.Addr().Unmap(), true
	}
	// Some test tools and proxies set it without a port.
	if a, err := netip.ParseAddr(remoteAddr); err == nil {
		return a.Unmap(), true
	}
	return netip.Addr{}, false
}

// isTrusted reports whether ip is inside one of the trusted proxy ranges.
func isTrusted(ip netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

package httpx

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/reqctx"
)

// seenIP sends a request through RealIP and returns the client IP the next
// handler found in its context ("" if none).
func seenIP(t *testing.T, trusted []netip.Prefix, remoteAddr string, xff ...string) string {
	t.Helper()
	var got string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ip, ok := reqctx.ClientIP(r.Context()); ok {
			got = ip.String()
		}
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remoteAddr
	for _, v := range xff {
		req.Header.Add("X-Forwarded-For", v)
	}
	RealIP(trusted)(next).ServeHTTP(httptest.NewRecorder(), req)
	return got
}

func TestRealIP(t *testing.T) {
	// Our nginx network and a CDN range.
	proxies := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.70.0.0/16"),
	}

	tests := []struct {
		name    string
		trusted []netip.Prefix
		remote  string
		xff     []string
		want    string
	}{
		{"no proxies configured", nil, "203.0.113.7:51000", nil, "203.0.113.7"},
		{"no proxies: header ignored", nil, "203.0.113.7:51000", []string{"1.2.3.4"}, "203.0.113.7"},
		{"IPv6 remote", nil, "[2001:db8::1]:51000", nil, "2001:db8::1"},
		{"IPv4 in IPv6 form", nil, "[::ffff:203.0.113.7]:51000", nil, "203.0.113.7"},
		{"remote without port", nil, "203.0.113.7", nil, "203.0.113.7"},

		{"direct client with fake header", proxies, "198.51.100.9:51000", []string{"1.2.3.4"}, "198.51.100.9"},
		{"through nginx", proxies, "10.0.0.5:40112", []string{"198.51.100.9"}, "198.51.100.9"},
		{"through CDN and nginx", proxies, "10.0.0.5:40112", []string{"198.51.100.9, 172.70.1.1"}, "198.51.100.9"},
		{"fake entry on the left is ignored", proxies, "10.0.0.5:40112", []string{"1.2.3.4, 198.51.100.9, 172.70.1.1"}, "198.51.100.9"},
		{"header split over two lines", proxies, "10.0.0.5:40112", []string{"1.2.3.4, 198.51.100.9", "172.70.1.1"}, "198.51.100.9"},
		{"proxy but no header", proxies, "10.0.0.5:40112", nil, "10.0.0.5"},
		{"only our proxies in the header", proxies, "10.0.0.5:40112", []string{"10.0.0.9, 172.70.1.1"}, "10.0.0.9"},
		{"malformed entry stops the walk", proxies, "10.0.0.5:40112", []string{"198.51.100.9, garbage, 172.70.1.1"}, "172.70.1.1"},
		{"spaces around entries", proxies, "10.0.0.5:40112", []string{"  198.51.100.9 ,  172.70.1.1 "}, "198.51.100.9"},
		{"IPv6 client through proxy", proxies, "10.0.0.5:40112", []string{"2001:db8::7"}, "2001:db8::7"},

		{"unparseable remote", nil, "not-an-address", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := seenIP(t, tt.trusted, tt.remote, tt.xff...); got != tt.want {
				t.Errorf("client IP = %q, want %q", got, tt.want)
			}
		})
	}
}

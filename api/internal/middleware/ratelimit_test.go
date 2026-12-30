package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pypx/api/internal/middleware"
)

// okHandler is a simple handler that always returns 200.
var okHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
})

func TestRateLimiter_AllowsRequestsWithinLimit(t *testing.T) {
	// burst=5, rate=10 — plenty of headroom for 3 requests
	limiter := middleware.NewRateLimiter(10, 5)
	handler := limiter.Limit(okHandler)

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "192.168.1.1:1234"
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("request %d: got %d, want %d", i+1, rr.Code, http.StatusOK)
		}
	}
}

func TestRateLimiter_Returns429WhenExhausted(t *testing.T) {
	// burst=2, rate=0.001 — refills almost never, so 3rd request should be rejected
	limiter := middleware.NewRateLimiter(0.001, 2)
	handler := limiter.Limit(okHandler)

	ip := "10.0.0.1:5000"

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = ip
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("request %d should be allowed, got %d", i+1, rr.Code)
		}
	}

	// Third request should be rate-limited
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Errorf("expected 429, got %d", rr.Code)
	}
}

func TestRateLimiter_TokenRefillOverTime(t *testing.T) {
	// burst=1, rate=100 — refills 100 tokens/sec, so after 20ms we should have ~2 tokens
	limiter := middleware.NewRateLimiter(100, 1)
	handler := limiter.Limit(okHandler)

	ip := "10.0.0.2:5000"

	// Consume the single burst token
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("first request should succeed, got %d", rr.Code)
	}

	// Next request immediately should fail
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("immediate second request should fail, got %d", rr.Code)
	}

	// Wait for refill: 100 tokens/sec → 1 token in 10ms; sleep 20ms to be safe
	time.Sleep(20 * time.Millisecond)

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("after refill, request should succeed, got %d", rr.Code)
	}
}

// A client that reaches the origin directly can send any CF-Connecting-IP or
// X-Forwarded-For, so neither may choose its bucket.
func TestRateLimiter_ForgedClientHeadersDoNotChooseBucket(t *testing.T) {
	limiter := middleware.NewRateLimiter(0.001, 1)
	handler := limiter.Limit(okHandler)

	if got := serve(handler, "10.0.0.1:1234", nil); got != http.StatusOK {
		t.Fatalf("first request should succeed, got %d", got)
	}
	for i, h := range []map[string]string{
		{"CF-Connecting-IP": "203.0.113.7"},
		{"CF-Connecting-IP": "203.0.113.8", "X-Forwarded-For": "9.9.9.9"},
		{"X-Forwarded-For": "198.51.100.9, 10.0.0.1"},
		{"X-Forwarded-For": "198.51.100.10"},
	} {
		if got := serve(handler, "10.0.0.1:"+strconv.Itoa(2000+i), h); got != http.StatusTooManyRequests {
			t.Errorf("request %d with forged %v should share the peer's bucket and be limited, got %d", i, h, got)
		}
	}
}

// Caddy sets X-Real-IP from {client_ip}; every visitor arrives from Caddy's one
// address, so X-Real-IP alone must separate their buckets.
func TestRateLimiter_XRealIPSelectsBucket(t *testing.T) {
	limiter := middleware.NewRateLimiter(0.001, 1)
	handler := limiter.Limit(okHandler)
	caddy := "172.18.0.5:40000"

	for _, ip := range []string{"203.0.113.7", "203.0.113.8", "2001:db8::1"} {
		if got := serve(handler, caddy, map[string]string{"X-Real-IP": ip}); got != http.StatusOK {
			t.Errorf("first request for %s should succeed, got %d", ip, got)
		}
	}
	for _, ip := range []string{"203.0.113.7", "2001:db8::1"} {
		if got := serve(handler, caddy, map[string]string{"X-Real-IP": ip}); got != http.StatusTooManyRequests {
			t.Errorf("second request for %s should be limited, got %d", ip, got)
		}
	}
}

// A value that is not an address must not become a map key: each distinct value
// would start its own full bucket, and Go accepts header values up to 1 MiB.
func TestRateLimiter_InvalidXRealIPFallsBackToRemoteAddr(t *testing.T) {
	limiter := middleware.NewRateLimiter(0.001, 1)
	handler := limiter.Limit(okHandler)

	if got := serve(handler, "172.18.0.5:1000", nil); got != http.StatusOK {
		t.Fatalf("first request should succeed, got %d", got)
	}
	for _, bad := range []string{"not-an-ip", "203.0.113.7:80", "fe80::1%eth0", strings.Repeat("a", 4096)} {
		if got := serve(handler, "172.18.0.5:2000", map[string]string{"X-Real-IP": bad}); got != http.StatusTooManyRequests {
			t.Errorf("X-Real-IP %.20q should fall back to RemoteAddr and be limited, got %d", bad, got)
		}
	}
	if n := limiter.VisitorCount(); n != 1 {
		t.Errorf("visitor count = %d, want 1: invalid X-Real-IP values must not create buckets", n)
	}
}

// Two connections from one IPv6 peer on different ports are one visitor.
func TestRateLimiter_PortsOfOneIPv6PeerShareBucket(t *testing.T) {
	limiter := middleware.NewRateLimiter(0.001, 1)
	handler := limiter.Limit(okHandler)

	if got := serve(handler, "[2001:db8::9]:1000", nil); got != http.StatusOK {
		t.Fatalf("first request should succeed, got %d", got)
	}
	if got := serve(handler, "[2001:db8::9]:2000", nil); got != http.StatusTooManyRequests {
		t.Errorf("same IPv6 peer on another port should share a bucket, got %d", got)
	}
}

func TestRateLimiter_IPv6PrefixesShareBucketsAcrossAddressSources(t *testing.T) {
	rl := middleware.NewRateLimiter(0.001, 1)
	defer rl.Close()
	h := rl.Limit(okHandler)

	for _, tc := range []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		want       int
	}{
		{"Caddy names first visitor", "172.18.0.5:1000", map[string]string{"X-Real-IP": "2001:db8:0:1234::1"}, http.StatusOK},
		{"web server names visitor on same /64", "172.18.0.4:1000", map[string]string{middleware.VisitorIPHeader: "2001:db8:0:1234:8000::1"}, http.StatusTooManyRequests},
		{"peer is on same /64", "[2001:db8:0:1234:ffff::1]:1000", nil, http.StatusTooManyRequests},
		{"peer is on adjacent /64", "[2001:db8:0:1235::1]:1000", nil, http.StatusOK},
	} {
		if got := serve(h, tc.remoteAddr, tc.headers); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := rl.VisitorCount(); got != 2 {
		t.Errorf("tracked visitors = %d, want one bucket per prefix (2)", got)
	}
}

func TestRateLimiter_IPv4MappedPeersUseIPv4Buckets(t *testing.T) {
	rl := middleware.NewRateLimiter(0.001, 1)
	defer rl.Close()
	h := rl.Limit(okHandler)

	if got := serve(h, "192.0.2.1:1000", nil); got != http.StatusOK {
		t.Fatalf("first IPv4 address: got %d, want 200", got)
	}
	if got := serve(h, "[::ffff:192.0.2.1]:1000", nil); got != http.StatusTooManyRequests {
		t.Errorf("same address in mapped form: got %d, want 429", got)
	}
	if got := serve(h, "[::ffff:192.0.2.2]:1000", nil); got != http.StatusOK {
		t.Errorf("different mapped address: got %d, want 200", got)
	}
}

func TestRateLimiter_RemoteAddrFallbackWhenNoHeaders(t *testing.T) {
	// burst=1, rate=0.001. With no proxy headers at all, fall back to
	// RemoteAddr (port stripped) — same host, different port, same bucket.
	limiter := middleware.NewRateLimiter(0.001, 1)
	handler := limiter.Limit(okHandler)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "9.9.9.9:1000"
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("first request should succeed, got %d", rr.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "9.9.9.9:2000"
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Errorf("second request from same host different port should be limited, got %d", rr.Code)
	}
}

func TestRateLimiter_DifferentIPsHaveIndependentLimits(t *testing.T) {
	// burst=1, rate=0.001
	limiter := middleware.NewRateLimiter(0.001, 1)
	handler := limiter.Limit(okHandler)

	ips := []string{"1.2.3.4:100", "5.6.7.8:100", "9.10.11.12:100"}

	// Each IP gets its own bucket — first request from each should succeed
	for _, ip := range ips {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = ip
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("IP %s first request should succeed, got %d", ip, rr.Code)
		}
	}

	// Second request from each IP should now be blocked
	for _, ip := range ips {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = ip
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusTooManyRequests {
			t.Errorf("IP %s second request should be blocked, got %d", ip, rr.Code)
		}
	}
}

func TestRateLimiter_CloseStopsCleanupGoroutine(t *testing.T) {
	// This test verifies that Close() stops the cleanup goroutine without hanging.
	// We run it with -race to catch any use-after-close data races.
	limiter := middleware.NewRateLimiter(10, 5)

	// Seed a visitor so the limiter is doing real work.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "1.2.3.4:1234"
	rr := httptest.NewRecorder()
	limiter.Limit(okHandler).ServeHTTP(rr, req)

	// Close must return promptly (goroutine receives on stop channel).
	done := make(chan struct{})
	go func() {
		limiter.Close()
		close(done)
	}()

	select {
	case <-done:
		// success
	case <-time.After(time.Second):
		t.Fatal("Close() did not return within 1s — cleanup goroutine may be stuck")
	}
}

func TestRateLimitHeaders(t *testing.T) {
	rl := middleware.NewRateLimiter(1, 1) // 1 req/s, burst 1 — second request must 429
	defer rl.Close()
	h := rl.Limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "10.1.2.3:555"

	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first request: %d", rec1.Code)
	}

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second request: %d, want 429", rec2.Code)
	}
	if ra := rec2.Header().Get("Retry-After"); ra == "" {
		t.Error("missing Retry-After")
	} else if n, err := strconv.Atoi(ra); err != nil || n < 1 {
		t.Errorf("Retry-After = %q, want integer >= 1", ra)
	}
	if rec2.Header().Get("X-RateLimit-Limit") != "1" {
		t.Errorf("X-RateLimit-Limit = %q", rec2.Header().Get("X-RateLimit-Limit"))
	}
	if rec2.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Errorf("X-RateLimit-Remaining = %q", rec2.Header().Get("X-RateLimit-Remaining"))
	}
}

func TestRateLimitHeaders_FractionalRate(t *testing.T) {
	rl := middleware.NewRateLimiter(0.5, 1) // 0.5 req/s, burst 1 — exercises non-integral X-RateLimit-Limit
	defer rl.Close()
	h := rl.Limit(okHandler)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.2.2.2:1"

	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, req)
	if rr1.Code != http.StatusOK {
		t.Fatalf("first request: %d", rr1.Code)
	}

	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("second request: %d, want 429", rr2.Code)
	}
	if got := rr2.Header().Get("X-RateLimit-Limit"); got != "0.5" {
		t.Errorf("X-RateLimit-Limit = %q, want %q", got, "0.5")
	}
}

// TestRateLimiter_ConcurrentDeniedRequestsDoNotAccumulateDebt is a regression
// test for a bug where computing Retry-After via lim.Reserve() + res.Cancel()
// mutated the token bucket: Cancel() only fully restores state when its
// reservation is still the most recent one recorded on the limiter, so
// concurrent 429s from the same IP raced each other and left real token
// debt (reviewer reproduced -5.99 tokens after 20 concurrent denials on a
// 1 req/s burst-1 limiter), extending lockouts beyond the configured rate.
// The fix computes Retry-After analytically from a read-only Tokens() call,
// so concurrent denials must never accumulate debt beyond the configured
// refill schedule.
func TestRateLimiter_ConcurrentDeniedRequestsDoNotAccumulateDebt(t *testing.T) {
	rl := middleware.NewRateLimiter(1, 1) // 1 req/s, burst 1
	defer rl.Close()
	h := rl.Limit(okHandler)
	ip := "10.5.5.5:1"

	// Seed request consumes the only token.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("seed request: %d", rr.Code)
	}

	// Fire many concurrent requests from the same IP. All must be denied.
	const n = 20
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = ip
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			codes[i] = rr.Code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusTooManyRequests {
			t.Errorf("concurrent request %d: got %d, want 429", i, c)
		}
	}

	// If token debt had accumulated (the pre-fix bug), refilling a single
	// token would take far longer than one refill interval. Sleeping just
	// over one refill interval (1s at this rate) must be enough for the
	// bucket to have a token available again.
	time.Sleep(1100 * time.Millisecond)

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("after refill wait, request should succeed (no token debt), got %d", rr.Code)
	}
}

func TestRateLimiter_CleanupStaleVisitors(t *testing.T) {
	limiter := middleware.NewRateLimiter(10, 5)

	// Seed a visitor
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "99.99.99.99:1234"
	rr := httptest.NewRecorder()
	limiter.Limit(okHandler).ServeHTTP(rr, req)

	initialCount := limiter.VisitorCount()
	if initialCount == 0 {
		t.Fatal("expected at least one visitor after a request")
	}

	// Mark the visitor as stale by setting last-seen to 11 minutes ago
	limiter.SetLastSeen("99.99.99.99", time.Now().Add(-11*time.Minute))

	// Run cleanup
	limiter.Cleanup()

	if limiter.VisitorCount() != 0 {
		t.Errorf("expected 0 visitors after cleanup, got %d", limiter.VisitorCount())
	}
}

// serve sends one request through the handler and returns its status code.
func serve(h http.Handler, remoteAddr string, headers map[string]string) int {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr.Code
}

// Source: audit finding perf-ssr-shared-rate-bucket. The web server renders
// pages for every visitor from one container address; each visitor it names
// must get their own bucket, or one crawler would starve everyone.
func TestRateLimiter_VisitorsNamedByWebServerGetSeparateBuckets(t *testing.T) {
	const webServer = "172.18.0.4:51000"
	// Burst of 1 and a negligible refill: a second request from the same
	// bucket is refused.
	h := middleware.NewRateLimiter(0.001, 1).Limit(okHandler)
	visitor := func(ip string) map[string]string { return map[string]string{middleware.VisitorIPHeader: ip} }

	if got := serve(h, webServer, visitor("198.51.100.1")); got != http.StatusOK {
		t.Fatalf("first request of visitor 1 = %d, want 200", got)
	}
	if got := serve(h, webServer, visitor("198.51.100.1")); got != http.StatusTooManyRequests {
		t.Errorf("second request of visitor 1 = %d, want 429", got)
	}
	if got := serve(h, webServer, visitor("198.51.100.2")); got != http.StatusOK {
		t.Errorf("first request of visitor 2 = %d, want 200 from their own bucket", got)
	}
	if got := serve(h, webServer, visitor("2001:db8::7")); got != http.StatusOK {
		t.Errorf("first request of an IPv6 visitor = %d, want 200 from their own bucket", got)
	}
	// Without a named visitor the web server's own address is the bucket.
	if got := serve(h, webServer, nil); got != http.StatusOK {
		t.Fatalf("first anonymous request = %d, want 200", got)
	}
	if got := serve(h, webServer, nil); got != http.StatusTooManyRequests {
		t.Errorf("second anonymous request = %d, want 429", got)
	}
}

// The header is trusted only when the request came straight from the web
// server. Caddy forwards any header a client sends, so a client can send it
// too; trusting it from them would let anyone pick their own bucket.
func TestRateLimiter_VisitorHeaderIsTrustedOnlyFromWebServer(t *testing.T) {
	cases := []struct {
		name        string
		remoteAddr  string
		extra       map[string]string
		wantTrusted bool
	}{
		{"private peer, no proxy header", "172.18.0.4:51000", nil, true},
		{"loopback peer", "127.0.0.1:51000", nil, true},
		{"IPv6 loopback peer", "[::1]:51000", nil, true},
		{"IPv4-mapped private peer", "[::ffff:10.0.0.9]:51000", nil, true},
		{"private peer, request came through Caddy (X-Forwarded-For set)", "172.18.0.3:51000", map[string]string{"X-Forwarded-For": "203.0.113.50"}, false},
		{"public peer", "203.0.113.9:51000", nil, false},
		{"peer address that does not parse", "garbage", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := middleware.NewRateLimiter(0.001, 1).Limit(okHandler)
			headers := func(visitor string) map[string]string {
				m := map[string]string{middleware.VisitorIPHeader: visitor}
				for k, v := range tc.extra {
					m[k] = v
				}
				return m
			}
			first := serve(h, tc.remoteAddr, headers("198.51.100.1"))
			second := serve(h, tc.remoteAddr, headers("198.51.100.2"))
			if first != http.StatusOK {
				t.Fatalf("first request = %d, want 200", first)
			}
			// A trusted header puts the second visitor in a fresh bucket; an
			// ignored one leaves both in the peer's bucket.
			if tc.wantTrusted && second != http.StatusOK {
				t.Errorf("header was ignored: second visitor = %d, want 200", second)
			}
			if !tc.wantTrusted && second != http.StatusTooManyRequests {
				t.Errorf("header was trusted: second visitor = %d, want 429", second)
			}
		})
	}
}

func TestRateLimiter_InvalidVisitorHeaderFallsBackToPeer(t *testing.T) {
	h := middleware.NewRateLimiter(0.001, 1).Limit(okHandler)
	const webServer = "172.18.0.4:51000"
	for i, bad := range []string{"not-an-ip", "198.51.100.1, 198.51.100.2", "198.51.100.1\x00", "999.1.1.1"} {
		got := serve(h, webServer, map[string]string{middleware.VisitorIPHeader: bad})
		want := http.StatusOK
		if i > 0 {
			want = http.StatusTooManyRequests // all share the web server's own bucket
		}
		if got != want {
			t.Errorf("header %q: status = %d, want %d", bad, got, want)
		}
	}
}

// Source: the task's cap on the limiter's visitor map. A flood of distinct
// addresses must not grow memory without bound, nor lock out a new visitor.
func TestRateLimiter_VisitorMapIsCapped(t *testing.T) {
	const max = 100
	rl := middleware.NewRateLimiter(10, 5, middleware.WithMaxVisitors(max))
	defer rl.Close()
	h := rl.Limit(okHandler)

	for i := 0; i < 1000; i++ {
		ip := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}).String()
		got := serve(h, "203.0.113.9:1", map[string]string{"X-Real-IP": ip})
		if got != http.StatusOK {
			t.Fatalf("request from new address #%d = %d, want 200", i, got)
		}
		if n := rl.VisitorCount(); n > max {
			t.Fatalf("tracked visitors = %d after %d addresses, want at most %d", n, i+1, max)
		}
	}
}

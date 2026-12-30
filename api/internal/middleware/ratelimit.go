// Package middleware provides HTTP middleware for the chi router.
package middleware

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const staleAfter = 10 * time.Minute

// VisitorIPHeader carries the visitor's address on a request the web server
// makes to render a page. Every such request reaches the API from the web
// server's own address, so without it one bucket would serve all visitors.
const VisitorIPHeader = "X-Pypx-Visitor-IP"

// defaultMaxVisitors bounds the visitor map, which a flood of distinct
// bucket keys would otherwise grow without limit.
const defaultMaxVisitors = 50_000

type visitor struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// RateLimiter applies one token bucket per IPv4 address or IPv6 /64 prefix.
type RateLimiter struct {
	mu       sync.Mutex
	visitors map[string]*visitor
	rate     rate.Limit // tokens per second
	burst    int
	stop     chan struct{}

	maxVisitors int
}

// Option configures a RateLimiter.
type Option func(*RateLimiter)

// WithMaxVisitors sets how many buckets the limiter tracks at once.
func WithMaxVisitors(n int) Option {
	return func(rl *RateLimiter) { rl.maxVisitors = n }
}

// NewRateLimiter creates a RateLimiter with the given sustained rate
// (tokens/second) and burst size per bucket.
// A background goroutine automatically purges stale entries every minute.
func NewRateLimiter(r float64, burst int, opts ...Option) *RateLimiter {
	rl := &RateLimiter{
		visitors:    make(map[string]*visitor),
		rate:        rate.Limit(r),
		burst:       burst,
		stop:        make(chan struct{}),
		maxVisitors: defaultMaxVisitors,
	}
	for _, opt := range opts {
		opt(rl)
	}
	go rl.cleanupLoop()
	return rl
}

// Limit is the chi-compatible middleware handler.
func (rl *RateLimiter) Limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, lim := rl.allow(bucketKey(extractIP(r)))
		if !ok {
			// Read-only: derive the retry delay analytically from the
			// current token count instead of Reserve()+Cancel(), which
			// mutates the bucket and drifts under concurrent 429s for that bucket
			// (Cancel only fully restores state when its reservation is
			// still the most recent one recorded on the limiter).
			tokens := lim.Tokens()
			var delay time.Duration
			if tokens < 1 {
				delay = time.Duration((1 - tokens) / float64(rl.rate) * float64(time.Second))
			}
			secs := int(math.Ceil(delay.Seconds()))
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			w.Header().Set("X-RateLimit-Limit", formatRate(rl.rate))
			remaining := int(tokens)
			if remaining < 0 {
				remaining = 0
			}
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
			http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// formatRate renders the configured rate for X-RateLimit-Limit. Integral
// rates print as plain integers (matching the existing contract); fractional
// rates (e.g. 0.5 req/s) would otherwise truncate to "0" via int(), which is
// misleading, so they print with their decimal value instead.
func formatRate(r rate.Limit) string {
	f := float64(r)
	if f == math.Trunc(f) {
		return strconv.Itoa(int(f))
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func (rl *RateLimiter) allow(key string) (bool, *rate.Limiter) {
	rl.mu.Lock()
	v, ok := rl.visitors[key]
	if !ok {
		if len(rl.visitors) >= rl.maxVisitors {
			// Drop an arbitrary visitor to make room. That resets one bucket
			// to full, but never locks out a new visitor as refusing to
			// allocate a bucket would.
			for old := range rl.visitors {
				delete(rl.visitors, old)
				break
			}
		}
		v = &visitor{limiter: rate.NewLimiter(rl.rate, rl.burst)}
		rl.visitors[key] = v
	}
	v.lastSeen = time.Now()
	lim := v.limiter
	rl.mu.Unlock()

	return lim.Allow(), lim
}

// bucketKey groups IPv6 addresses by /64 so rotating interface identifiers
// within a subnet does not grant fresh tokens.
func bucketKey(address string) string {
	ip, err := netip.ParseAddr(address)
	switch {
	case err != nil || ip.Is4():
		return address
	case ip.Is4In6():
		return ip.Unmap().String()
	default:
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
}

// extractIP returns the client IP for rate-limit bucketing.
//
// Precedence:
//  1. X-Pypx-Visitor-IP, from the web server only — see forwardedVisitor.
//  2. X-Real-IP. In production only Caddy and the web server can reach the
//     API (docker-compose.prod.yml exposes 8080 to the compose network only).
//     Caddy sets X-Real-IP from {client_ip}, which equals CF-Connecting-IP
//     only when the TCP peer is inside Cloudflare's ranges and the peer's own
//     address otherwise, so a client cannot choose its bucket.
//  3. RemoteAddr (port stripped), for requests that carry neither, such as
//     local development.
//
// Never read CF-Connecting-IP or X-Forwarded-For here: a client that reaches
// the origin directly controls both. Anything that publishes the API port to
// clients must set X-Real-IP itself or drop it.
func extractIP(r *http.Request) string {
	if ip, ok := forwardedVisitor(r); ok {
		return ip
	}
	if ip, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("X-Real-IP"))); err == nil && ip.Zone() == "" {
		return ip.Unmap().String()
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// forwardedVisitor returns the visitor address the web server named in
// VisitorIPHeader, when the request can only have come from the web server.
//
// Caddy forwards any header a client sends, so the header alone proves
// nothing. The web server calls the API directly over the private network;
// every request through Caddy carries the X-Forwarded-For header that Caddy
// always adds. A request therefore counts only when its peer is a loopback
// or private address and it has no X-Forwarded-For. The value must be a
// valid IP address, so a bad header cannot create buckets with arbitrary
// names.
func forwardedVisitor(r *http.Request) (string, bool) {
	v := strings.TrimSpace(r.Header.Get(VisitorIPHeader))
	if v == "" || r.Header.Get("X-Forwarded-For") != "" {
		return "", false
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return "", false
	}
	if p := peer.Addr().Unmap(); !p.IsLoopback() && !p.IsPrivate() {
		return "", false
	}
	visitor, err := netip.ParseAddr(v)
	if err != nil {
		return "", false
	}
	return visitor.Unmap().WithZone("").String(), true
}

// Close stops the cleanup goroutine started by NewRateLimiter.
func (rl *RateLimiter) Close() {
	close(rl.stop)
}

// cleanupLoop periodically removes visitors that haven't been seen recently.
func (rl *RateLimiter) cleanupLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			rl.Cleanup()
		case <-rl.stop:
			return
		}
	}
}

// Cleanup removes visitors that haven't been seen in the last staleAfter window.
// Exported so tests can trigger it directly.
func (rl *RateLimiter) Cleanup() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	cutoff := time.Now().Add(-staleAfter)
	for key, v := range rl.visitors {
		if v.lastSeen.Before(cutoff) {
			delete(rl.visitors, key)
		}
	}
}

// VisitorCount returns the current number of tracked buckets. Used in tests.
func (rl *RateLimiter) VisitorCount() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.visitors)
}

// SetLastSeen overrides the last-seen time for the bucket containing ip. Used in tests.
func (rl *RateLimiter) SetLastSeen(ip string, t time.Time) {
	key := bucketKey(ip)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if v, ok := rl.visitors[key]; ok {
		v.lastSeen = t
	}
}

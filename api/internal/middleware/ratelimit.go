// Package middleware provides HTTP middleware for the chi router.
package middleware

import (
	"math"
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
// addresses would otherwise grow without limit.
const defaultMaxVisitors = 50_000

// visitor holds the rate limiter and last-seen time for a single IP.
type visitor struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// RateLimiter is a per-IP token bucket rate limiter middleware.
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

// WithMaxVisitors sets how many addresses the limiter tracks at once.
func WithMaxVisitors(n int) Option {
	return func(rl *RateLimiter) { rl.maxVisitors = n }
}

// NewRateLimiter creates a RateLimiter where each IP gets a token bucket
// with the given sustained rate (tokens/second) and burst size.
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
		ip := extractIP(r)
		ok, lim := rl.allow(ip)
		if !ok {
			// Read-only: derive the retry delay analytically from the
			// current token count instead of Reserve()+Cancel(), which
			// mutates the bucket and drifts under concurrent same-IP 429s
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

// allow checks the token bucket for ip and records the visit time.
func (rl *RateLimiter) allow(ip string) (bool, *rate.Limiter) {
	rl.mu.Lock()
	v, ok := rl.visitors[ip]
	if !ok {
		if len(rl.visitors) >= rl.maxVisitors {
			// Drop an arbitrary visitor to make room. That resets one bucket
			// to full, which costs a flooder nothing it did not have (each
			// forged address already starts full) and never locks out a real
			// visitor, as refusing newcomers would.
			for old := range rl.visitors {
				delete(rl.visitors, old)
				break
			}
		}
		v = &visitor{limiter: rate.NewLimiter(rl.rate, rl.burst)}
		rl.visitors[ip] = v
	}
	v.lastSeen = time.Now()
	lim := v.limiter
	rl.mu.Unlock()

	return lim.Allow(), lim
}

// extractIP returns the client IP for rate-limit bucketing.
//
// Precedence (matches the Cloudflare → Caddy → API deploy topology):
//  0. X-Pypx-Visitor-IP, from the web server only — see forwardedVisitor.
//  1. CF-Connecting-IP — set authoritatively by Cloudflare; a client cannot
//     spoof it through Cloudflare because Cloudflare overwrites it.
//  2. Rightmost X-Forwarded-For entry — appended by Caddy (the nearest
//     trusted proxy), so it is the immediate TCP peer, not client-supplied.
//     The LEFTMOST entry is fully client-controlled and must never be used:
//     Caddy trusts Cloudflare (Caddyfile trusted_proxies) and both append
//     to, rather than replace, a client-supplied XFF chain.
//  3. RemoteAddr (port stripped) — direct connections in local dev.
func extractIP(r *http.Request) string {
	if ip, ok := forwardedVisitor(r); ok {
		return ip
	}
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		return cf
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		// Rightmost entry — appended by the nearest trusted proxy.
		if idx := strings.LastIndexByte(xff, ','); idx != -1 {
			return strings.TrimSpace(xff[idx+1:])
		}
		return strings.TrimSpace(xff)
	}
	// RemoteAddr is host:port
	addr := r.RemoteAddr
	if idx := strings.LastIndexByte(addr, ':'); idx != -1 {
		return addr[:idx]
	}
	return addr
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
	for ip, v := range rl.visitors {
		if v.lastSeen.Before(cutoff) {
			delete(rl.visitors, ip)
		}
	}
}

// VisitorCount returns the current number of tracked IPs. Used in tests.
func (rl *RateLimiter) VisitorCount() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.visitors)
}

// SetLastSeen overrides the last-seen time for an IP. Used in tests.
func (rl *RateLimiter) SetLastSeen(ip string, t time.Time) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if v, ok := rl.visitors[ip]; ok {
		v.lastSeen = t
	}
}

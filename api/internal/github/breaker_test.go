package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pypx/api/internal/circuitbreaker"
)

// githubWith returns a client whose breaker has a short cooldown and whose
// upstream answers every request through handler.
func githubWith(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := NewClient(WithBaseURL(srv.URL))
	// Production uses New(5, 30*time.Second); a short cooldown keeps the test fast.
	c.breaker = circuitbreaker.New(5, 50*time.Millisecond)
	return c
}

func tripBreaker(t *testing.T, c *Client, down *atomic.Bool) {
	t.Helper()
	down.Store(true)
	for i := 0; i < 5; i++ {
		_, _ = c.FetchReleases(context.Background(), "psf", "requests")
	}
	if c.breaker.State() != circuitbreaker.Open {
		t.Fatalf("breaker state = %v after 5 failures, want Open", c.breaker.State())
	}
	down.Store(false)
	time.Sleep(100 * time.Millisecond) // past the cooldown
}

// Source: audit finding ext-breaker-halfopen-latch. GitHub answering 404 for a
// deleted repo, or 403 for a private one, shows GitHub is up. The probe that
// gets such an answer must close the breaker.
func TestBreakerClosesWhenProbeFindsNoRepo(t *testing.T) {
	for name, status := range map[string]int{"404": http.StatusNotFound, "403 without rate limiting": http.StatusForbidden} {
		for _, call := range []string{"releases", "repo info"} {
			t.Run(name+"/"+call, func(t *testing.T) {
				var down atomic.Bool
				c := githubWith(t, func(w http.ResponseWriter, r *http.Request) {
					if down.Load() {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					if r.URL.Path == "/repos/psf/requests/releases" {
						_, _ = w.Write([]byte(`[]`))
						return
					}
					http.Error(w, "gone", status)
				})
				tripBreaker(t, c, &down)

				var err error
				if call == "releases" {
					_, err = c.FetchReleases(context.Background(), "gone", "repo")
				} else {
					_, err = c.FetchRepoInfo(context.Background(), "gone", "repo")
				}
				if err != nil {
					t.Fatalf("probe for a missing repo: %v", err)
				}
				if c.breaker.State() != circuitbreaker.Closed {
					t.Fatalf("breaker state after the probe = %v, want Closed", c.breaker.State())
				}
				if _, err := c.FetchReleases(context.Background(), "psf", "requests"); err != nil {
					t.Fatalf("healthy repo after the probe: %v", err)
				}
			})
		}
	}
}

// A rate-limit answer shows GitHub is up, and the client's own gate then stops
// further requests until the limit resets, so a probe that gets one closes the
// breaker instead of leaving it half open.
func TestBreakerClosesWhenProbeIsRateLimited(t *testing.T) {
	var down atomic.Bool
	c := githubWith(t, func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	tripBreaker(t, c, &down)

	if _, err := c.FetchReleases(context.Background(), "psf", "requests"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("probe: err = %v, want ErrRateLimited", err)
	}
	if c.breaker.State() != circuitbreaker.Closed {
		t.Fatalf("breaker state after a rate-limited probe = %v, want Closed", c.breaker.State())
	}
}

func TestBreakerIgnoresVisitorsWhoLeave(t *testing.T) {
	c := githubWith(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
			_, _ = w.Write([]byte(`[]`))
		case <-r.Context().Done():
		}
	})

	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(10*time.Millisecond, cancel)
		if _, err := c.FetchReleases(ctx, "psf", "requests"); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled request %d: err = %v, want context.Canceled", i+1, err)
		}
	}
	if c.breaker.State() != circuitbreaker.Closed {
		t.Fatalf("breaker state after 5 cancelled requests = %v, want Closed", c.breaker.State())
	}
}

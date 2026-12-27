package pypi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pypx/api/internal/circuitbreaker"
)

const requestsJSON = `{"info":{"name":"requests","version":"2.32.3"},"releases":{"2.32.3":[]},"urls":[]}`

// fakePyPI answers like pypi.org: 200 for requests, 404 for any other
// project, and 503 while down is set. hits counts every request it receives.
func fakePyPI(t *testing.T, down *atomic.Bool, hits *atomic.Int64) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case down.Load():
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case r.URL.Path == "/pypi/requests/json", r.URL.Path == "/pypi/requests/2.32.3/json":
			_, _ = w.Write([]byte(requestsJSON))
		default:
			http.NotFound(w, r)
		}
	}))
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
		if _, err := c.FetchPackage(context.Background(), "requests"); err == nil {
			t.Fatal("fetch against a down PyPI succeeded")
		}
	}
	if c.breaker.State() != circuitbreaker.Open {
		t.Fatalf("breaker state = %v after 5 failures, want Open", c.breaker.State())
	}
	down.Store(false)
	time.Sleep(100 * time.Millisecond) // past the cooldown
}

// Source: audit finding apisec-breaker-wedge / ext-breaker-halfopen-latch.
// The first request after the cooldown is a typo; PyPI answered 404, which
// shows it is up, so the breaker must close instead of staying half-open.
func TestBreakerClosesWhenProbeGetsNotFound(t *testing.T) {
	probes := map[string]func(c *Client) error{
		"package": func(c *Client) error {
			_, err := c.FetchPackage(context.Background(), "no-such-package")
			return err
		},
		"version": func(c *Client) error {
			_, err := c.FetchPackageAtVersion(context.Background(), "requests", "0.0.1")
			return err
		},
	}
	for name, probe := range probes {
		t.Run(name, func(t *testing.T) {
			var down atomic.Bool
			var hits atomic.Int64
			c := fakePyPI(t, &down, &hits)
			tripBreaker(t, c, &down)

			if err := probe(c); !errors.Is(err, ErrNotFound) {
				t.Fatalf("probe error = %v, want ErrNotFound", err)
			}
			if c.breaker.State() != circuitbreaker.Closed {
				t.Fatalf("breaker state after a 404 probe = %v, want Closed", c.breaker.State())
			}
			if _, err := c.FetchPackage(context.Background(), "requests"); err != nil {
				t.Fatalf("healthy package after the probe: %v", err)
			}
		})
	}
}

// Source: audit finding ext-request-context-shared-work. Visitors who leave
// before PyPI answers must not open the breaker for everyone else.
func TestBreakerIgnoresVisitorsWhoLeave(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
			_, _ = w.Write([]byte(requestsJSON))
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	c := NewClient(WithBaseURL(slow.URL)) // production breaker: 5 failures, 30 s cooldown

	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(10*time.Millisecond, cancel) // the visitor closes the tab
		if _, err := c.FetchPackage(ctx, "requests"); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled request %d: err = %v, want context.Canceled", i+1, err)
		}
		short, cancelShort := context.WithTimeout(context.Background(), 10*time.Millisecond)
		_, _ = c.FetchPackage(short, "requests") // a caller with a short deadline
		cancelShort()
	}

	if _, err := c.FetchPackage(context.Background(), "requests"); err != nil {
		t.Fatalf("next visitor with a healthy PyPI: %v", err)
	}
}

// PyPI being slow past the client's own timeout is a real failure.
func TestBreakerCountsClientTimeout(t *testing.T) {
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer hung.Close()
	c := NewClient(WithBaseURL(hung.URL))
	c.httpClient.Timeout = 20 * time.Millisecond
	c.breaker = circuitbreaker.New(2, 30*time.Second)

	for i := 0; i < 2; i++ {
		_, _ = c.FetchPackage(context.Background(), "requests")
	}
	if c.breaker.State() != circuitbreaker.Open {
		t.Fatalf("breaker state after 2 client timeouts = %v, want Open", c.breaker.State())
	}
}

// Source: audit finding apisec-breaker-wedge. Five ~9 KB names that pypi.org
// answers 414 opened the breaker; they must be refused before any request.
func TestOversizedNamesNeverReachPyPI(t *testing.T) {
	var down atomic.Bool
	var hits atomic.Int64
	c := fakePyPI(t, &down, &hits)

	for i := 0; i < 5; i++ {
		long := strings.Repeat("a", 9000-i)
		if _, err := c.FetchPackage(context.Background(), long); err == nil {
			t.Fatalf("a %d-character name was accepted", len(long))
		}
	}
	if hits.Load() != 0 {
		t.Errorf("upstream received %d requests for oversized names, want 0", hits.Load())
	}
	if c.breaker.State() != circuitbreaker.Closed {
		t.Errorf("breaker state = %v, want Closed", c.breaker.State())
	}
}

func TestValidateNameLengthBoundary(t *testing.T) {
	if err := ValidateName(strings.Repeat("a", MaxNameLength)); err != nil {
		t.Errorf("name of %d characters rejected: %v", MaxNameLength, err)
	}
	if err := ValidateName(strings.Repeat("a", MaxNameLength+1)); err == nil {
		t.Errorf("name of %d characters accepted", MaxNameLength+1)
	}
}

// Source: PEP 503 name normalization; pypi.org serves every spelling alike.
func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		"requests":            "requests",
		"Django":              "django",
		"typing_extensions":   "typing-extensions",
		"typing--extensions":  "typing-extensions",
		"typing.-_extensions": "typing-extensions",
		"Zope.Interface":      "zope-interface",
		"ruamel.yaml.clib":    "ruamel-yaml-clib",
		"a1-B2_c3":            "a1-b2-c3",
	}
	for in, want := range cases {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every spelling of one project must reach PyPI as the same request, so a
// caller cannot make unlimited fetches and cache rows for one project.
func TestSpellingsOfOneProjectRequestTheSamePath(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(requestsJSON))
	}))
	defer srv.Close()
	c := NewClient(WithBaseURL(srv.URL))

	for _, spelling := range []string{"Typing_Extensions", "typing--extensions", "typing.-_extensions"} {
		if _, err := c.FetchPackage(context.Background(), spelling); err != nil {
			t.Fatalf("FetchPackage(%q): %v", spelling, err)
		}
	}
	if _, err := c.FetchPackageAtVersion(context.Background(), "Typing_Extensions", "4.12.2"); err != nil {
		t.Fatalf("FetchPackageAtVersion: %v", err)
	}

	want := []string{
		"/pypi/typing-extensions/json",
		"/pypi/typing-extensions/json",
		"/pypi/typing-extensions/json",
		"/pypi/typing-extensions/4.12.2/json",
	}
	if strings.Join(paths, " ") != strings.Join(want, " ") {
		t.Errorf("upstream paths = %v, want %v", paths, want)
	}
}

package pypi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/pypx/api/internal/circuitbreaker"
)

// The staged migration promises JSON fallback during a Simple API outage,
// even when enough index requests have failed to open its breaker.
func TestSimpleBreakerDoesNotBlockMetadataFallback(t *testing.T) {
	legacy, err := os.ReadFile("../handler/testdata/simple-migration/requests-json.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/simple/requests/":
			http.Error(w, "bad gateway", http.StatusBadGateway)
		case "/pypi/requests/json":
			_, _ = w.Write(legacy)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := NewClient(WithBaseURL(srv.URL))
	for range 5 {
		if _, err := c.FetchSimple(t.Context(), "requests"); err == nil || errors.Is(err, circuitbreaker.ErrOpen) {
			t.Fatalf("expected a real upstream failure before the breaker opens: %v", err)
		}
	}
	if _, err := c.FetchSimple(t.Context(), "requests"); !errors.Is(err, circuitbreaker.ErrOpen) {
		t.Fatalf("Simple breaker did not open: %v", err)
	}
	got, err := c.FetchPackage(t.Context(), "requests")
	if err != nil {
		t.Fatal(err)
	}
	if got.Info.Name != "requests" || len(got.Releases["2.32.1"]) != 2 {
		t.Errorf("JSON fallback lost the recorded requests 2.32.1 files: %+v", got.Info)
	}
}

// The migration reuses the status endpoint's byte cap, even if the start of
// an out-of-bounds response happens to be a valid project index.
func TestFetchSimpleRejectsBodyOverCap(t *testing.T) {
	body, err := os.ReadFile("testdata/simple-requests.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
		space := []byte(strings.Repeat(" ", 32<<10))
		for range 1024 {
			if _, err := w.Write(space); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	c := NewClient(WithBaseURL(srv.URL))
	if index, err := c.FetchSimple(t.Context(), "requests"); err == nil || index != nil {
		t.Error("oversized response was accepted as a complete project index")
	}
}

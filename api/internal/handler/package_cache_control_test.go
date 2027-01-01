package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
)

// Wait for the write, not for PyPI to respond: the next request must read the refreshed row.
type rawRefreshCache struct {
	*ttlCache
	refreshed chan struct{}
}

func (c *rawRefreshCache) Set(key string, val []byte, ttl time.Duration) error {
	if err := c.ttlCache.Set(key, val, ttl); err != nil {
		return err
	}
	if key == "raw:requests" {
		close(c.refreshed)
	}
	return nil
}

// Every route that shows raw PyPI metadata sends a minute while that row is
// stale and an hour once it is fresh (#453). Summary and both compare forms
// used to take the hour from the release history alone, so a stale raw row
// kept it in every release mode.
func TestRawPackageRoutesCacheControl(t *testing.T) {
	raw, simple := releaseFixture(t, "requests", "json"), releaseFixture(t, "requests", "simple")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pypi/requests/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		case "/simple/requests/":
			_, _ = w.Write(simple)
		case "/v1/query":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"vulns":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	client := pypi.NewClient(pypi.WithBaseURL(upstream.URL))
	osvClient := osv.NewClient(osv.WithBaseURL(upstream.URL))
	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	for _, mode := range []ReleaseSource{ReleasesJSON, ReleasesCompare, ReleasesSimple} {
		for _, path := range []string{
			"/api/packages/requests.txt",
			"/api/packages/requests/versions",
			"/api/packages/requests/dependencies",
			"/api/packages/requests/summary.txt",
			"/api/compare?pkgs=requests",
			"/api/compare.txt?pkgs=requests",
		} {
			t.Run(fmt.Sprintf("%s %s", mode, path), func(t *testing.T) {
				store := &rawRefreshCache{ttlCache: newTTLCache(), refreshed: make(chan struct{})}
				store.put("raw:requests", raw, 2*time.Hour)
				// Compare reads py.typed from the latest wheel; a row for the
				// fixture's 2.34.2 keeps that read off files.pythonhosted.org.
				store.put("typed:requests:2.34.2", []byte("0"), 0)
				pkg := NewPackageHandler(client, store, WithReleaseSource(mode))
				summary := NewSummaryHandler(pkg, osvClient)
				compare := NewCompareHandler(pkg, client, osvClient, idx)
				r := chi.NewRouter()
				r.Get("/api/packages/{name}", pkg.Serve)
				r.Get("/api/packages/{name}/versions", pkg.GetVersions)
				r.Get("/api/packages/{name}/dependencies", pkg.GetDependencies)
				r.Get("/api/packages/{name}/summary.txt", summary.Get)
				r.Get("/api/compare", compare.GetJSON)
				r.Get("/api/compare.txt", compare.Get)

				stale := releaseGET(r, path)
				if got := stale.Header().Get("Cache-Control"); stale.Code != http.StatusOK || got != "public, max-age=60" {
					t.Errorf("stale response: status %d, Cache-Control %q; want 200 and public, max-age=60", stale.Code, got)
				}

				select {
				case <-store.refreshed:
				case <-time.After(5 * time.Second):
					t.Fatal("raw package cache was not refreshed")
				}
				fresh := releaseGET(r, path)
				if got := fresh.Header().Get("Cache-Control"); fresh.Code != http.StatusOK || got != "public, max-age=3600" {
					t.Errorf("fresh response: status %d, Cache-Control %q; want 200 and public, max-age=3600", fresh.Code, got)
				}
			})
		}
	}
}

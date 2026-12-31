package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/pypi"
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

func TestRawPackageRoutesCacheControl(t *testing.T) {
	// Match the JSON package page (#453): a stale response is cacheable
	// for a minute, not another hour.
	raw := releaseFixture(t, "requests", "json")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/requests/json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(upstream.Close)
	client := pypi.NewClient(pypi.WithBaseURL(upstream.URL))

	for _, route := range []struct{ name, suffix string }{
		{"text", ".txt"},
		{"versions", "/versions"},
		{"dependencies", "/dependencies"},
	} {
		t.Run(route.name, func(t *testing.T) {
			store := &rawRefreshCache{ttlCache: newTTLCache(), refreshed: make(chan struct{})}
			store.put("raw:requests", raw, 2*time.Hour)
			h := NewPackageHandler(client, store)
			r := chi.NewRouter()
			r.Get("/api/packages/{name}", h.Serve)
			r.Get("/api/packages/{name}/versions", h.GetVersions)
			r.Get("/api/packages/{name}/dependencies", h.GetDependencies)
			path := "/api/packages/requests" + route.suffix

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

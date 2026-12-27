package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/safego"
)

const typingExtensionsJSON = `{
	"info": {"name": "typing_extensions", "version": "4.12.2", "summary": "Backported and Experimental Type Hints for Python 3.8+",
		"description": "", "description_content_type": "", "requires_python": ">=3.8", "requires_dist": null, "project_urls": null, "classifiers": null},
	"releases": {"4.12.2": [{"filename": "typing_extensions-4.12.2-py3-none-any.whl", "size": 37438, "packagetype": "bdist_wheel",
		"python_version": "py3", "upload_time_iso_8601": "2024-06-07T18:52:43.916272Z"}]},
	"urls": [{"filename": "typing_extensions-4.12.2-py3-none-any.whl", "size": 37438, "packagetype": "bdist_wheel",
		"python_version": "py3", "upload_time_iso_8601": "2024-06-07T18:52:43.916272Z"}]
}`

// packageRouter serves PackageHandler.Get over a fake PyPI that answers every
// project with typing_extensions after delay, or never when hang is true.
func packageRouter(t *testing.T, delay time.Duration, hang bool, hits *atomic.Int64) (*chi.Mux, *PackageHandler) {
	t.Helper()
	// The fetch cache.Load starts outlives the request that asked for it, so a
	// hanging upstream is released when the test ends, not when that fetch's
	// own timeout does.
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if hang {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		time.Sleep(delay)
		_, _ = w.Write([]byte(typingExtensionsJSON))
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(func() { close(release) })

	sqlite, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("cache: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })

	h := NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(upstream.URL)), cache.NewMemoryCache(sqlite, 100))
	r := chi.NewRouter()
	r.Get("/api/packages/{name}", h.Get)
	return r, h
}

// Source: audit finding ext-request-context-shared-work. The first visitor to
// miss the cache closes their tab while PyPI is still answering; visitors who
// joined the same fetch must still get the package.
func TestPackageGet_FirstVisitorLeavingDoesNotFailOthers(t *testing.T) {
	var hits atomic.Int64
	router, _ := packageRouter(t, 400*time.Millisecond, false, &hits)

	leaverCtx, leave := context.WithCancel(context.Background())
	defer leave()
	var wg sync.WaitGroup
	var leaverBody, patientBody string
	var patientCode int
	wg.Add(2)
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/packages/typing-extensions", nil).WithContext(leaverCtx))
		leaverBody = rec.Body.String()
	}()
	time.Sleep(50 * time.Millisecond) // the leaver is the first caller and leads the fetch
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/packages/typing-extensions", nil))
		patientCode, patientBody = rec.Code, rec.Body.String()
	}()
	time.Sleep(100 * time.Millisecond)
	leave()
	wg.Wait()

	if patientCode != http.StatusOK || !strings.Contains(patientBody, `"version":"4.12.2"`) {
		t.Errorf("visitor who stayed got %d %q, want 200 with the package", patientCode, patientBody)
	}
	if leaverBody != "" {
		t.Errorf("visitor who left was written a response: %q", leaverBody)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("PyPI requests = %d, want 1 shared fetch", got)
	}
}

// A PyPI that never answers must release every waiter at the work timeout.
func TestPackageGet_SharedFetchEndsAtWorkTimeout(t *testing.T) {
	var hits atomic.Int64
	router, h := packageRouter(t, 0, true, &hits)
	h.workTimeout = 50 * time.Millisecond

	start := time.Now()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/packages/typing-extensions", nil))

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("request took %v, want it to end near the 50 ms work timeout", elapsed)
	}
}

// Source: audit finding missed-name-spelling-cache-growth. Every PEP 503
// spelling of one project must share one PyPI fetch and one cache entry.
func TestPackageGet_SpellingsShareOneFetch(t *testing.T) {
	var hits atomic.Int64
	router, _ := packageRouter(t, 0, false, &hits)

	for _, spelling := range []string{"typing-extensions", "Typing_Extensions", "typing--extensions", "typing.-_extensions"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/packages/"+spelling, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", spelling, rec.Code)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("PyPI requests for 4 spellings = %d, want 1", got)
	}
}

// Source: audit finding apisec-breaker-wedge. A name too long for PyPI is
// answered 400 here, without a PyPI request.
func TestPackageGet_OversizedNameIsRefusedWithoutUpstreamRequest(t *testing.T) {
	var hits atomic.Int64
	router, _ := packageRouter(t, 0, false, &hits)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/packages/"+strings.Repeat("a", 9000), nil))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
	if hits.Load() != 0 {
		t.Errorf("PyPI requests = %d, want 0", hits.Load())
	}
}

// panicOnSet is a cache whose writes of one key panic, standing in for a bug in
// the code that runs on the shared fetch's goroutine.
type panicOnSet struct {
	cache.Cacher
	key string
}

func (c panicOnSet) Set(key string, value []byte, ttl time.Duration) error {
	if key == c.key {
		panic("cache write failed")
	}
	return c.Cacher.Set(key, value, ttl)
}

// Source: AGENTS.md. singleflight runs the shared fetch on a goroutine that
// chi's Recoverer does not cover, so a panic there must come back as a 502, not
// end the process.
func TestPackageGet_PanicInSharedFetchIsA502(t *testing.T) {
	var hits atomic.Int64
	router, h := packageRouter(t, 0, false, &hits)
	h.cache = panicOnSet{Cacher: h.cache, key: "pkg:typing-extensions"}

	before := safego.Panics()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/packages/typing-extensions", nil))

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	if got := safego.Panics() - before; got != 1 {
		t.Errorf("recovered panics = %d, want 1", got)
	}
}

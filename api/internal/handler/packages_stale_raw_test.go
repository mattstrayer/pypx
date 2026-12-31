package handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
)

// A package page miss may fall back to stale PyPI metadata, but must not turn
// that fallback into a fresh page row, even while the raw key is in backoff.
func TestPackageGet_DoesNotCachePageBuiltFromStaleRaw(t *testing.T) {
	const rawKey, pageKey = "raw:six", "pkg:six"
	readFixture := func(version string) []byte {
		t.Helper()
		data, err := os.ReadFile("testdata/six-" + version + ".json")
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	db, path := mustTempCache(t)
	if err := db.Set(rawKey, readFixture("1.15.0"), time.Hour); err != nil {
		t.Fatal(err)
	}
	backdateCache(t, path, rawKey)
	store := cache.NewMemoryCache(db, 16)

	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/six/json" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(upstream.Close)
	router := setupRouter(handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(upstream.URL)), store))

	checkPage := func(t *testing.T, wantVersion, wantCacheControl string) []byte {
		t.Helper()
		rec := serve(router, "/api/packages/six")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
		}
		var page handler.PackageResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode page: %v", err)
		}
		if page.Version != wantVersion || rec.Header().Get("Cache-Control") != wantCacheControl {
			t.Errorf("served version %q with Cache-Control %q, want %q with %q", page.Version, rec.Header().Get("Cache-Control"), wantVersion, wantCacheControl)
		}
		return rec.Body.Bytes()
	}

	for _, phase := range []string{"refresh fails", "raw key in backoff"} {
		t.Run(phase, func(t *testing.T) {
			checkPage(t, "1.15.0", "public, max-age=60")
			if row, _, err := store.Get(pageKey, time.Hour); err != nil || row != nil {
				t.Errorf("page cache has row = %v, error = %v; want no row and no error", row != nil, err)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("PyPI calls = %d, want 1 total", n)
			}
		})
	}

	if err := store.Set(rawKey, readFixture("1.16.0"), time.Hour); err != nil {
		t.Fatal(err)
	}
	body := checkPage(t, "1.16.0", "public, max-age=3600")
	if row, fresh, err := store.Get(pageKey, time.Hour); err != nil || !fresh || !bytes.Equal(row, body) {
		t.Errorf("page cache matches response = %v, fresh = %v, error = %v; want the fresh response stored", bytes.Equal(row, body), fresh, err)
	}
}

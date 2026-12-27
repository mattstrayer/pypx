package handler_test

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/search"
)

// TestHealthReadiness covers the readiness requirement from the deploy audit
// (ops-03): /api/health must answer 503 when a database cannot write, the
// search index is empty or the data volume is nearly full, and name which check
// failed, because production once served 200 from a full disk.
func TestHealthReadiness(t *testing.T) {
	tests := []struct {
		name       string
		seedIndex  bool
		closeCache bool
		closeIndex bool
		minFree    uint64
		wantCode   int
		wantStatus string
		wantFailed map[string]string
		wantCount  int64
	}{
		{name: "healthy", seedIndex: true, minFree: handler.MinFreeBytes, wantCode: http.StatusOK, wantStatus: "ok", wantCount: 3},
		{name: "empty index", minFree: handler.MinFreeBytes, wantCode: http.StatusServiceUnavailable, wantStatus: "unavailable", wantFailed: map[string]string{"index": "empty"}},
		{name: "cache database not writable", seedIndex: true, closeCache: true, minFree: handler.MinFreeBytes, wantCode: http.StatusServiceUnavailable, wantStatus: "unavailable", wantFailed: map[string]string{"cache": "error"}, wantCount: 3},
		{name: "search database not writable", seedIndex: true, closeIndex: true, minFree: handler.MinFreeBytes, wantCode: http.StatusServiceUnavailable, wantStatus: "unavailable", wantFailed: map[string]string{"search": "error", "index": "unknown"}},
		{name: "volume nearly full", seedIndex: true, minFree: math.MaxUint64, wantCode: http.StatusServiceUnavailable, wantStatus: "unavailable", wantFailed: map[string]string{"disk": "low"}, wantCount: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			c, err := cache.New(filepath.Join(dir, "pypx.db"))
			if err != nil {
				t.Fatal(err)
			}
			idx, err := search.NewIndex(filepath.Join(dir, "pypx.db-search"))
			if err != nil {
				t.Fatal(err)
			}
			if tt.seedIndex {
				entries := []search.PackageEntry{{Name: "requests"}, {Name: "django"}, {Name: "flask"}}
				if err := idx.UpsertBatch(entries); err != nil {
					t.Fatal(err)
				}
			}
			h := handler.NewHealth(c, idx, filepath.Join(dir, "pypx.db"), tt.minFree)
			if tt.closeCache {
				_ = c.Close()
			} else {
				defer c.Close()
			}
			if tt.closeIndex {
				_ = idx.Close()
			} else {
				defer idx.Close()
			}

			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/health", nil))

			if rr.Code != tt.wantCode {
				t.Fatalf("status code = %d, want %d; body %s", rr.Code, tt.wantCode, rr.Body)
			}
			var got handler.HealthResponse
			if err := json.NewDecoder(rr.Body).Decode(&got); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if got.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", got.Status, tt.wantStatus)
			}
			if got.IndexPackages != tt.wantCount {
				t.Errorf("index_packages = %d, want %d", got.IndexPackages, tt.wantCount)
			}
			for _, check := range []string{"cache", "search", "index", "disk"} {
				want := "ok"
				if w, failed := tt.wantFailed[check]; failed {
					want = w
				}
				if got.Checks[check] != want {
					t.Errorf("checks[%s] = %q, want %q", check, got.Checks[check], want)
				}
			}
			if tt.wantCode == http.StatusOK && got.DiskFreeBytes == 0 {
				t.Error("disk_free_bytes = 0 on a healthy volume")
			}
		})
	}
}

// TestHealthKeepsDatabasesIntact guards the readiness write: repeated probes,
// as the 30-second Docker health check makes, must not disturb package rows.
func TestHealthKeepsDatabasesIntact(t *testing.T) {
	dir := t.TempDir()
	c, err := cache.New(filepath.Join(dir, "pypx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	idx, err := search.NewIndex(filepath.Join(dir, "pypx.db-search"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if err := idx.UpsertBatch([]search.PackageEntry{{Name: "requests"}, {Name: "django"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Set("pkg:requests", []byte(`{"name":"requests"}`), 0); err != nil {
		t.Fatal(err)
	}
	h := handler.NewHealth(c, idx, filepath.Join(dir, "pypx.db"), handler.MinFreeBytes)
	for i := 0; i < 5; i++ {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/health", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("probe %d: status %d: %s", i, rr.Code, rr.Body)
		}
	}
	n, err := idx.Count()
	if err != nil || n != 2 {
		t.Fatalf("index count = %d, %v; want 2", n, err)
	}
	data, _, err := c.Get("pkg:requests", 0)
	if err != nil || string(data) != `{"name":"requests"}` {
		t.Fatalf("cache row = %q, %v", data, err)
	}
}

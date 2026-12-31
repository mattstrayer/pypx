package handler_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/search"
)

// TestHealthReadiness: /api/health must answer 503, and name the check that
// failed, when a database cannot write, the search index is empty or the data
// volume is nearly full.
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

// Source: the v1.5.4 rollback, whose release log showed nothing of why the new
// API never turned healthy. The container log is all a failed release prints of
// the API, so the readiness check must log its first answer and each change,
// naming the failed check and its error, and add nothing while the answer stays
// the same: Docker asks every 30 seconds. The lock is the one the cache sweep's
// VACUUM holds.
func TestHealthLogsEachChangeOfItsAnswer(t *testing.T) {
	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(orig) })

	dir := t.TempDir()
	path := filepath.Join(dir, "pypx.db")
	c, err := cache.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	idx, err := search.NewIndex(filepath.Join(dir, "pypx.db-search"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	h := handler.NewHealth(c, idx, path, handler.MinFreeBytes)
	probe := func(want int) {
		t.Helper()
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/health", nil))
		if rr.Code != want {
			t.Fatalf("status code = %d, want %d; body %s", rr.Code, want, rr.Body)
		}
	}

	probe(http.StatusServiceUnavailable)
	probe(http.StatusServiceUnavailable)
	if err := idx.UpsertBatch([]search.PackageEntry{{Name: "requests"}, {Name: "django"}, {Name: "flask"}}); err != nil {
		t.Fatal(err)
	}
	probe(http.StatusOK)
	probe(http.StatusOK)

	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	lock, err := writer.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(t.Context(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	probe(http.StatusServiceUnavailable)
	if _, err := lock.ExecContext(t.Context(), `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	probe(http.StatusOK)

	var got []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if i := strings.Index(line, "readiness: "); i >= 0 {
			got = append(got, line[i:])
		}
	}
	want := []string{
		"readiness: unavailable: search index: no packages",
		"readiness: ok, 3 packages in the search index",
		"readiness: unavailable: cache: database is locked",
		"readiness: ok, 3 packages in the search index",
	}
	if len(got) != len(want) {
		t.Fatalf("readiness lines = %q, want %d lines like %q", got, len(want), want)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("readiness line %d = %q, want it to start with %q", i, got[i], want[i])
		}
	}
}

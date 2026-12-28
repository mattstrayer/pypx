package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
)

// fakePyPI serves recorded PyPI JSON for six (no dot in its name) and
// zope.interface (a dotted name), and 404 for any other project. The API asks
// PyPI for the PEP 503 normalized name, so the dotted project is served at
// zope-interface.
func fakePyPI(t *testing.T) *httptest.Server {
	t.Helper()
	fixtures := map[string]string{
		"/pypi/six/json":            "../../internal/handler/testdata/six.json",
		"/pypi/zope-interface/json": "testdata/zope.interface.json",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, ok := fixtures[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		body, err := os.ReadFile(file)
		if err != nil {
			t.Errorf("read fixture: %v", err)
			http.Error(w, "fixture", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testRouter(t *testing.T) http.Handler {
	t.Helper()
	pypiSrv := fakePyPI(t)
	sqliteCache, err := cache.New(filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqliteCache.Close() })
	pkg := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), cache.NewMemoryCache(sqliteCache, 100))

	// The other handlers stay nil: only the package routes are requested.
	passThrough := func(next http.Handler) http.Handler { return next }
	return newRouter(apiHandlers{Package: pkg}, passThrough)
}

func get(t *testing.T, router http.Handler, path, accept string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// Intent (PYPX-49 defect 3): /api/packages/zope.interface.txt answered 404
// "package not found" because chi cannot match "{name}.txt" when the name has
// a dot, so the request reached the JSON route with the ".txt" in the name.
func TestPackageRoutesServeTextAndJSONForEveryName(t *testing.T) {
	router := testRouter(t)

	cases := []struct {
		name   string
		path   string
		accept string
		text   bool
		pkg    string
	}{
		{"plain name json", "/api/packages/six", "", false, "six"},
		{"plain name text", "/api/packages/six.txt", "", true, "six"},
		{"dotted name json", "/api/packages/zope.interface", "", false, "zope.interface"},
		{"dotted name text", "/api/packages/zope.interface.txt", "", true, "zope.interface"},
		{"plain name negotiated to text", "/api/packages/six", "text/plain", true, "six"},
		{"dotted name negotiated to text", "/api/packages/zope.interface", "text/plain", true, "zope.interface"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := get(t, router, tc.path, tc.accept)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, body %q", tc.path, rec.Code, rec.Body.String())
			}
			ct := rec.Header().Get("Content-Type")
			if tc.text {
				if !strings.HasPrefix(ct, "text/plain") {
					t.Fatalf("Content-Type = %q, want text/plain", ct)
				}
				if !strings.Contains(rec.Body.String(), tc.pkg) {
					t.Errorf("text body does not mention %q: %.200s", tc.pkg, rec.Body.String())
				}
				return
			}
			if !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", ct)
			}
			var body struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Name != tc.pkg {
				t.Errorf("name = %q, want %q", body.Name, tc.pkg)
			}
		})
	}
}

func TestPackageRouteRejectsUnknownAndInvalidNames(t *testing.T) {
	router := testRouter(t)
	for path, want := range map[string]int{
		"/api/packages/no.such.package.txt": http.StatusNotFound,
		"/api/packages/no.such.package":     http.StatusNotFound,
		"/api/packages/.txt":                http.StatusBadRequest,
		"/api/packages/..%2Fhealth":         http.StatusBadRequest,
	} {
		if rec := get(t, router, path, ""); rec.Code != want {
			t.Errorf("GET %s = %d, want %d (%q)", path, rec.Code, want, rec.Body.String())
		}
	}
}

// Intent: the production health check and the deploy script
// read /api/health through this router, so it must answer with the readiness
// handler's verdict. A new volume has an empty search index and must not be
// served as healthy.
func TestHealthRouteReportsAnEmptyIndexAsUnavailable(t *testing.T) {
	dir := t.TempDir()
	sqliteCache, err := cache.New(filepath.Join(dir, "pypx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqliteCache.Close() })
	idx, err := search.NewIndex(filepath.Join(dir, "pypx.db-search"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	passThrough := func(next http.Handler) http.Handler { return next }
	router := newRouter(apiHandlers{
		Health: handler.NewHealth(sqliteCache, idx, filepath.Join(dir, "pypx.db"), handler.MinFreeBytes),
	}, passThrough)

	rec := get(t, router, "/api/health", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /api/health on an empty index = %d, want 503; body %s", rec.Code, rec.Body)
	}
	var got handler.HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if got.Checks["index"] != "empty" {
		t.Errorf("index check = %q, want \"empty\"; body %s", got.Checks["index"], rec.Body)
	}
}

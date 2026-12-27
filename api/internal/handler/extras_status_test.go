package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/conda"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
)

// Regression: PEP 792 project status is only in the Simple API. The
// indexes served here are recorded: typed-ast is archived, livetech-utils is
// quarantined and its JSON API page is 404, requests is active.
func TestExtrasHandler_ReportsPEP792ProjectStatus(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/simple/"):
			name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/simple/"), "/")
			body, err := os.ReadFile(filepath.Join("..", "pypi", "testdata", "simple-"+name+".json"))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Write(body) //nolint:errcheck
		case r.URL.Path == "/pypi/typed-ast/json", r.URL.Path == "/pypi/requests/json":
			name := strings.Split(r.URL.Path, "/")[2]
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"info":{"name":%q,"version":"1.0"},"urls":[],"releases":{}}`, name)
		default:
			http.NotFound(w, r)
		}
	}))
	defer pypiSrv.Close()

	condaSrv := httptest.NewServer(http.HandlerFunc(http.NotFound))
	defer condaSrv.Close()

	sqlite, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	memCache := cache.NewMemoryCache(sqlite, 100)

	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	pkgHandler := handler.NewPackageHandler(pypiClient, memCache)
	h := handler.NewExtrasHandler(pypiClient, conda.NewClient(conda.WithBaseURL(condaSrv.URL)), nil, pkgHandler, memCache)

	router := chi.NewRouter()
	router.Get("/api/packages/{name}/extras", h.Get)
	router.Get("/api/packages/{name}/extras.txt", h.GetText)

	get := func(path string) string {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	for name, want := range map[string]string{
		"typed-ast":      "archived",
		"livetech-utils": "quarantined",
		"requests":       "active",
	} {
		var resp handler.ExtrasResponse
		if err := json.Unmarshal([]byte(get("/api/packages/"+name+"/extras")), &resp); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if resp.ProjectStatus == nil || resp.ProjectStatus.Status != want {
			t.Errorf("%s: project_status = %+v, want %q", name, resp.ProjectStatus, want)
		}
	}

	if text := get("/api/packages/typed-ast/extras.txt"); !strings.Contains(text, "project_status: archived\n") {
		t.Errorf("typed-ast text missing project_status: archived:\n%s", text)
	}
	if text := get("/api/packages/requests/extras.txt"); strings.Contains(text, "project_status") {
		t.Errorf("an active project must not add a project_status line:\n%s", text)
	}
}

// A Simple API outage must not hide the project status for a day: the answer
// is served without it but not stored, and the next visitor gets it.
func TestExtrasHandler_SimpleAPIOutageIsNotCached(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/simple/") {
			http.NotFound(w, r)
			return
		}
		if down.Load() {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		body, err := os.ReadFile(filepath.Join("..", "pypi", "testdata", "simple-typed-ast.json"))
		if err != nil {
			t.Error(err)
		}
		w.Write(body) //nolint:errcheck
	}))
	defer pypiSrv.Close()
	condaSrv := httptest.NewServer(http.HandlerFunc(http.NotFound))
	defer condaSrv.Close()

	c := handler.NewTTLCache()
	h := handler.NewExtrasHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), conda.NewClient(conda.WithBaseURL(condaSrv.URL)), nil, nil, c)
	r := extrasRouter(h)

	rec := serve(r, "/api/packages/typed-ast/extras")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "project_status") {
		t.Errorf("body = %s, want no project_status while the Simple API is down", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", got)
	}
	if c.Wrote("extras:typed-ast") {
		t.Fatal("the answer built during the outage was stored")
	}

	down.Store(false)
	rec = serve(r, "/api/packages/typed-ast/extras")
	var resp handler.ExtrasResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ProjectStatus == nil || resp.ProjectStatus.Status != "archived" {
		t.Errorf("after recovery project_status = %+v, want archived", resp.ProjectStatus)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=86400" {
		t.Errorf("after recovery Cache-Control = %q, want the full day", got)
	}
}

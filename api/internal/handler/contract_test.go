package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	gh "github.com/pypx/api/internal/github"
	"github.com/pypx/api/internal/gitlab"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
)

func recorded(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func checkContract(t *testing.T, rr *httptest.ResponseRecorder, schema string) map[string]any {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	doc, err := openapi3.NewLoader().LoadFromFile("openapi.gen.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if err := doc.Components.Schemas[schema].Value.VisitJSON(body, openapi3.MultiErrors()); err != nil {
		t.Fatal(err)
	}
	return body
}

// The approved package-page fix requires real handler responses to satisfy OpenAPI.
func TestPackageResponseContract(t *testing.T) {
	fixtures := map[string][]byte{"types-requests": recorded(t, "types-requests"), "six": recorded(t, "six")}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, data := range fixtures {
			if strings.Contains(r.URL.Path, "/"+name+"/") {
				_, _ = w.Write(data)
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	c, err := cache.New(filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	h := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(upstream.URL)), c)
	for _, name := range []string{"types-requests", "six"} {
		t.Run(name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			setupRouter(h).ServeHTTP(rr, httptest.NewRequest("GET", "/api/packages/"+name, nil))
			body := checkContract(t, rr, "PackageResponse")
			if body["name"] != name {
				t.Fatalf("name = %v", body["name"])
			}
		})
	}
	t.Run("legacy cached response", func(t *testing.T) {
		if err := c.Set("pkg:types-requests", recorded(t, "types-requests-cached"), time.Hour); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		setupRouter(h).ServeHTTP(rr, httptest.NewRequest("GET", "/api/packages/types-requests", nil))
		body := checkContract(t, rr, "PackageResponse")
		if len(body["maintainers"].([]any)) != 0 {
			t.Fatal("expected no maintainers")
		}
	})
}

func TestCompareAndDiffResponseContract(t *testing.T) {
	six := recorded(t, "six")
	v15 := recorded(t, "six-1.15.0")
	v16 := recorded(t, "six-1.16.0")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pypi/six/json":
			_, _ = w.Write(six)
		case "/pypi/six/1.15.0/json":
			_, _ = w.Write(v15)
		case "/pypi/six/1.16.0/json":
			_, _ = w.Write(v16)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	emptyService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer emptyService.Close()
	// A ":memory:" database is private to each pooled connection, so the
	// concurrent fetches in compare leave connections that lack the tables.
	c, err := cache.New(filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	idx, err := search.NewIndex(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	client := pypi.NewClient(pypi.WithBaseURL(upstream.URL))
	pkg := handler.NewPackageHandler(client, c)
	compare := handler.NewCompareHandler(pkg, client, osv.NewClient(osv.WithBaseURL(emptyService.URL)), idx)
	router := chi.NewRouter()
	router.Get("/api/compare", compare.GetJSON)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest("GET", "/api/compare?pkgs=six,missing", nil))
	body := checkContract(t, rr, "CompareInput")
	if len(body["packages"].([]any)) != 1 || len(body["skipped"].([]any)) != 1 {
		t.Fatalf("unexpected compare: %s", rr.Body.String())
	}
	for _, version := range []string{"1.15.0", "1.16.0"} {
		if err := c.Set(handler.DocsErrKey("six", version), []byte("unavailable"), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	docs := handler.NewDocsHandler(client, c)
	cl := handler.NewChangelogHandler(gh.NewClient(gh.WithBaseURL(emptyService.URL)), gitlab.NewClient(gitlab.WithBaseURL(emptyService.URL)), c, pkg)
	diff := handler.NewDiffHandler(client, c, docs, cl, pkg)
	router.Get("/api/packages/{name}/diff", diff.GetJSON)
	rr = httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest("GET", "/api/packages/six/diff?from=1.15.0&to=1.16.0", nil))
	body = checkContract(t, rr, "DiffInput")
	if body["package"] != "six" {
		t.Fatalf("unexpected diff: %s", rr.Body.String())
	}
}

package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/conda"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/safego"
	"github.com/pypx/api/internal/search"
)

// Tests in this file cover text that anyone who can publish to PyPI controls.
// The reST description "0\n\f" (three bytes) used to panic the renderer. A
// panic outside the request goroutine, as in /api/compare's fan-out or the
// stale-while-revalidate refresh, ended the whole API process.

// formFeedPackageJSON is PyPI's JSON for a package whose reST description is
// the three-byte crasher.
func formFeedPackageJSON(name, version string) string {
	desc, _ := json.Marshal("0\n\f")
	return `{"info":{"name":"` + name + `","version":"` + version + `","summary":"s",` +
		`"description":` + string(desc) + `,"description_content_type":"text/x-rst"},"urls":[],"releases":{}}`
}

func newFormFeedPyPI(t *testing.T, version *atomic.Value) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(formFeedPackageJSON("evilpkg", version.Load().(string)))) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newOSVEmpty(t *testing.T) *osv.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"vulns":[]}`)) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return osv.NewClient(osv.WithBaseURL(srv.URL))
}

func serve(r http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func TestFormFeedDescription_EveryEndpointAnswers(t *testing.T) {
	var version atomic.Value
	version.Store("1.0.0")
	pypiSrv := newFormFeedPyPI(t, &version)

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	osvClient := newOSVEmpty(t)
	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	pkg := handler.NewPackageHandler(pypiClient, c)
	compare := handler.NewCompareHandler(pkg, pypiClient, osvClient, idx)
	summary := handler.NewSummaryHandler(pkg, osvClient)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}", pkg.Get)
	r.Get("/api/packages/{name}.txt", pkg.GetText)
	r.Get("/api/packages/{name}/summary.txt", summary.Get)
	r.Get("/api/compare", compare.GetJSON)
	r.Get("/api/compare.txt", compare.Get)

	for _, path := range []string{
		"/api/packages/evilpkg.txt",
		"/api/packages/evilpkg/summary.txt",
		"/api/compare.txt?pkgs=evilpkg",
		"/api/compare?pkgs=evilpkg",
	} {
		w := serve(r, path)
		if w.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200: %s", path, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "evilpkg") {
			t.Errorf("GET %s does not mention the package: %s", path, w.Body.String())
		}
	}

	// The package page still renders the description, as plain paragraphs.
	w := serve(r, "/api/packages/evilpkg")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/packages/evilpkg = %d, want 200: %s", w.Code, w.Body.String())
	}
	var page struct {
		DescriptionHTML string `json:"description_html"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.DescriptionHTML != "<p>0</p>\n" {
		t.Errorf("description_html = %q, want %q", page.DescriptionHTML, "<p>0</p>\n")
	}
}

// A stale package page is served at once and refreshed in a goroutine. When the
// refreshed description is the crasher, that goroutine used to end the process.
func TestFormFeedDescription_StaleRefreshDoesNotCrash(t *testing.T) {
	var version atomic.Value
	version.Store("1.0.0")
	pypiSrv := newFormFeedPyPI(t, &version)
	c, dbPath := mustTempCache(t)
	pkg := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), c)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}", pkg.Get)

	if w := serve(r, "/api/packages/evilpkg"); w.Code != http.StatusOK {
		t.Fatalf("priming request = %d: %s", w.Code, w.Body.String())
	}
	backdateCache(t, dbPath, "pkg:evilpkg")
	version.Store("2.0.0")

	if w := serve(r, "/api/packages/evilpkg"); w.Code != http.StatusOK {
		t.Fatalf("stale request = %d, want 200", w.Code)
	}
	safego.Wait()

	w := serve(r, "/api/packages/evilpkg")
	var page struct {
		Version         string `json:"version"`
		DescriptionHTML string `json:"description_html"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Version != "2.0.0" || page.DescriptionHTML != "<p>0</p>\n" {
		t.Errorf("after refresh: version %q, description_html %q; want 2.0.0 and %q", page.Version, page.DescriptionHTML, "<p>0</p>\n")
	}
}

// Panics in fan-out goroutines must not end the process whatever their cause.
// A nil dependency is a deterministic way to make each goroutine panic.
func TestCompare_PanickingGoroutinesDoNotEndTheProcess(t *testing.T) {
	var version atomic.Value
	version.Store("1.0.0")
	pypiSrv := newFormFeedPyPI(t, &version)
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	osvClient := newOSVEmpty(t)
	pkg := handler.NewPackageHandler(pypiClient, c)

	t.Run("secondary signal goroutine panics", func(t *testing.T) {
		before := safego.Panics()
		// A nil search index panics in the downloads goroutine of fetchOne.
		compare := handler.NewCompareHandler(pkg, pypiClient, osvClient, nil)
		r := chi.NewRouter()
		r.Get("/api/compare", compare.GetJSON)

		w := serve(r, "/api/compare?pkgs=evilpkg")

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
		safego.Wait() // a goroutine counts its panic after its own deferred Done
		if got := safego.Panics() - before; got != 1 {
			t.Errorf("recovered %d panics, want 1", got)
		}
		var out struct {
			Packages []struct{ Name string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Packages) != 1 || out.Packages[0].Name != "evilpkg" {
			t.Errorf("packages = %+v, want evilpkg kept without its downloads", out.Packages)
		}
	})

	t.Run("whole package goroutine panics", func(t *testing.T) {
		before := safego.Panics()
		// A nil package handler panics in fetchOne itself.
		compare := handler.NewCompareHandler(nil, pypiClient, osvClient, nil)
		r := chi.NewRouter()
		r.Get("/api/compare", compare.GetJSON)

		w := serve(r, "/api/compare?pkgs=evilpkg")

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
		safego.Wait() // a goroutine counts its panic after its own deferred Done
		if got := safego.Panics() - before; got != 1 {
			t.Errorf("recovered %d panics, want 1", got)
		}
		var out struct {
			Skipped []struct{ Name, Reason string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Skipped) != 1 || out.Skipped[0].Name != "evilpkg" || out.Skipped[0].Reason != "fetch error" {
			t.Errorf("skipped = %+v, want evilpkg skipped with fetch error", out.Skipped)
		}
	})
}

func TestExtras_PanickingGoroutineDoesNotEndTheProcess(t *testing.T) {
	var version atomic.Value
	version.Store("1.0.0")
	pypiSrv := newFormFeedPyPI(t, &version)
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	pkg := handler.NewPackageHandler(pypiClient, c)
	before := safego.Panics()

	// A nil conda client panics in the conda goroutine.
	var condaClient *conda.Client
	extras := handler.NewExtrasHandler(pypiClient, condaClient, nil, pkg, c)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/extras", extras.Get)

	w := serve(r, "/api/packages/evilpkg/extras")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	safego.Wait() // a goroutine counts its panic after its own deferred Done
	if got := safego.Panics() - before; got != 1 {
		t.Errorf("recovered %d panics, want 1", got)
	}
	var out struct {
		CondaForge *conda.CondaForgeInfo `json:"conda_forge"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.CondaForge != nil {
		t.Errorf("conda_forge = %+v, want null for a goroutine that panicked", out.CondaForge)
	}
}

// A diff section whose goroutine panics is reported as unavailable, not as "no
// changes", and the other sections still answer.
func TestDiff_PanickingSectionIsReportedUnavailable(t *testing.T) {
	pypiURL, pypiSrv := newDiffTestServer(t)
	defer pypiSrv.Close()
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiURL))
	pkg := handler.NewPackageHandler(pypiClient, c)
	before := safego.Panics()

	// Nil changelog and docs handlers panic in their goroutines; the
	// dependency section needs neither.
	diff := handler.NewDiffHandler(pypiClient, c, nil, nil, pkg)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/diff.txt", diff.Get)

	w := serve(r, "/api/packages/httpx/diff.txt?from=0.26.0&to=0.28.1")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		"## changelog\n# unavailable: fetch error",
		"## api changes\n# unavailable: could not extract docs for either version",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("diff does not contain %q:\n%s", want, body)
		}
	}
	if !strings.Contains(body, "+ added: anyio") {
		t.Errorf("dependency section lost:\n%s", body)
	}
	// The changelog goroutine panics once. The api section's two goroutines
	// each panic and report through their channels.
	safego.Wait() // a goroutine counts its panic after its own deferred Done
	if got := safego.Panics() - before; got != 3 {
		t.Errorf("recovered %d panics, want 3", got)
	}
}

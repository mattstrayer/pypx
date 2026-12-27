package handler_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
)

// osvQueries is an OSV stand-in that records the version each query asked
// about, keyed by package name, and answers with a fixed body.
type osvQueries struct {
	mu       sync.Mutex
	versions map[string]string
	calls    int
}

func newOSVQueries(t *testing.T, answer string) (*osv.Client, *osvQueries) {
	t.Helper()
	q := &osvQueries{versions: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Version string `json:"version"`
			Package struct {
				Name string `json:"name"`
			} `json:"package"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		q.mu.Lock()
		q.versions[body.Package.Name] = body.Version
		q.calls++
		q.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, answer)
	}))
	t.Cleanup(srv.Close)
	return osv.NewClient(osv.WithBaseURL(srv.URL)), q
}

func (q *osvQueries) versionFor(name string) (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	v, ok := q.versions[name]
	return v, ok
}

// newSecurityRouter serves the security routes over a PyPI stand-in whose
// latest release of every package is latest; a latest of "" makes PyPI answer
// 404 for every package.
func newSecurityRouter(t *testing.T, osvClient *osv.Client, latest string) *chi.Mux {
	t.Helper()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if latest == "" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"info":{"name":"requests","version":%q},"urls":[],"releases":{}}`, latest)
	}))
	t.Cleanup(pypiSrv.Close)

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	memCache := cache.NewMemoryCache(c, 100)

	pkg := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), memCache)
	h := handler.NewSecurityHandler(osvClient, memCache, pkg)

	r := chi.NewRouter()
	r.Get("/api/packages/{name}/security", h.Get)
	r.Get("/api/packages/{name}/security.txt", h.GetText)
	return r
}

const osvOneAdvisory = `{"vulns":[{"id":"GHSA-test","summary":"Test vuln","database_specific":{"severity":"HIGH"},"references":[{"url":"https://example.com"}]}]}`

func TestSecurityHandlerGet(t *testing.T) {
	osvClient, _ := newOSVQueries(t, osvOneAdvisory)
	r := newSecurityRouter(t, osvClient, "2.32.3")

	req := httptest.NewRequest(http.MethodGet, "/api/packages/requests/security", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	var resp handler.SecurityResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Package != "requests" {
		t.Errorf("package = %q, want requests", resp.Package)
	}
	if len(resp.Vulns) != 1 {
		t.Errorf("vulns count = %d, want 1", len(resp.Vulns))
	}
}

func TestSecurityHandlerInvalidName(t *testing.T) {
	r := newSecurityRouter(t, osv.NewClient(), "2.32.3")

	req := httptest.NewRequest(http.MethodGet, "/api/packages/../etc/security", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code == http.StatusOK {
		t.Error("expected non-200 for invalid package name")
	}
}

func TestSecurityHandlerGetText(t *testing.T) {
	osvClient, _ := newOSVQueries(t, osvOneAdvisory)
	r := newSecurityRouter(t, osvClient, "2.32.3")

	req := httptest.NewRequest(http.MethodGet, "/api/packages/httpx/security.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	contentType := w.Header().Get("Content-Type")
	if !strings.HasPrefix(contentType, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain*", contentType)
	}

	body := w.Body.String()
	for _, want := range []string{"package: httpx\n", "version: 2.32.3\n", "vuln_count: 1\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("body does not contain %q:\n%s", want, body)
		}
	}
}

// Regression: an empty ?version= used to query every release ever
// published, which is how Django 6.1.4 showed 341 vulnerabilities. The route
// documents that an empty version means the latest release.
func TestSecurityHandlerVersionScoping(t *testing.T) {
	cases := []struct {
		name, url, wantVersion string
	}{
		{"no version means latest", "/api/packages/requests/security", "2.32.3"},
		{"empty version means latest", "/api/packages/requests/security?version=", "2.32.3"},
		{"explicit version is kept", "/api/packages/requests/security?version=2.31.0", "2.31.0"},
		{"text route, no version means latest", "/api/packages/requests/security.txt", "2.32.3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			osvClient, queries := newOSVQueries(t, `{}`)
			r := newSecurityRouter(t, osvClient, "2.32.3")

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.url, nil))

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
			}
			got, ok := queries.versionFor("requests")
			if !ok {
				t.Fatal("OSV was never queried")
			}
			if got != tc.wantVersion {
				t.Errorf("OSV queried for version %q, want %q", got, tc.wantVersion)
			}
		})
	}
}

// Regression: a package PyPI does not know answered 200 with
// vuln_count 0, which reads as "no known vulnerabilities".
func TestSecurityHandlerUnknownPackageIs404(t *testing.T) {
	for _, url := range []string{
		"/api/packages/zzz-no-such-pkg-0xq/security",
		"/api/packages/zzz-no-such-pkg-0xq/security.txt",
	} {
		t.Run(url, func(t *testing.T) {
			osvClient, queries := newOSVQueries(t, `{}`)
			r := newSecurityRouter(t, osvClient, "")

			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))

			if w.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404; body: %s", w.Code, w.Body.String())
			}
			if queries.calls != 0 {
				t.Errorf("OSV was queried %d times for a package that does not exist", queries.calls)
			}
		})
	}
}

// pypiProjectJSON is a PyPI project document with the given name and versions.
func pypiProjectJSON(name string, versions ...string) string {
	releases := make([]string, len(versions))
	for i, v := range versions {
		releases[i] = fmt.Sprintf(`%q: [{"filename": "%s-%s-py3-none-any.whl", "size": 1000, "packagetype": "bdist_wheel", "python_version": "py3", "upload_time_iso_8601": "2024-01-0%dT00:00:00Z"}]`, v, name, v, i+1)
	}
	return fmt.Sprintf(`{"info": {"name": %q, "version": %q}, "releases": {%s}, "urls": []}`,
		name, versions[len(versions)-1], strings.Join(releases, ","))
}

// securityPackages returns a real PackageHandler over a fake PyPI that knows
// requests (2.30.0, 2.31.0) and httpx (0.27.0); every other project is a 404.
func securityPackages(t *testing.T, c cache.Cacher) *handler.PackageHandler {
	t.Helper()
	return securityPackagesCounting(t, c, &atomic.Int64{})
}

// securityPackagesCounting is securityPackages that adds one to hits for each
// request the fake PyPI receives.
func securityPackagesCounting(t *testing.T, c cache.Cacher, hits *atomic.Int64) *handler.PackageHandler {
	t.Helper()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/pypi/requests/json":
			fmt.Fprint(w, pypiProjectJSON("requests", "2.30.0", "2.31.0"))
		case "/pypi/httpx/json":
			fmt.Fprint(w, pypiProjectJSON("httpx", "0.27.0"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(pypiSrv.Close)
	return handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), c)
}

// securityServer runs SecurityHandler over a fake OSV and a fake PyPI that
// each count their requests.
func securityServer(t *testing.T) (router *chi.Mux, osvQ *osvQueries, pypiHits *atomic.Int64, store cache.Cacher) {
	t.Helper()
	osvClient, osvQ := newOSVQueries(t, osvOneAdvisory)
	pypiHits = &atomic.Int64{}

	sqlite, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	t.Cleanup(func() { sqlite.Close() })
	store = cache.NewMemoryCache(sqlite, 100)

	h := handler.NewSecurityHandler(osvClient, store, securityPackagesCounting(t, store, pypiHits))
	router = chi.NewRouter()
	router.Get("/api/packages/{name}/security", h.Get)
	router.Get("/api/packages/{name}/security.txt", h.GetText)
	return router, osvQ, pypiHits, store
}

// osvCalls is how many requests the fake OSV has received.
func osvCalls(q *osvQueries) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.calls
}

func getStatus(router http.Handler, target string) int {
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w.Code
}

// Source: audit finding apisec-unbounded-cache-keys. Each distinct ?version=
// used to cost an OSV request and a cache row that nothing removes.
func TestSecurityHandlerRefusesBadVersionsWithoutOSVOrCacheRow(t *testing.T) {
	router, osvQ, _, store := securityServer(t)

	cases := []struct {
		name   string
		target string
		want   int
	}{
		{"version with path characters", "/api/packages/requests/security?version=../../etc", http.StatusBadRequest},
		{"version with whitespace", "/api/packages/requests/security?version=not%20a%20version", http.StatusBadRequest},
		{"oversized version", "/api/packages/requests/security?version=" + strings.Repeat("9", 8000), http.StatusBadRequest},
		{"well-formed version the package never released", "/api/packages/requests/security?version=9.9.9", http.StatusBadRequest},
		{"unknown package", "/api/packages/no-such-package-zz/security", http.StatusNotFound},
		{"unknown package with a version", "/api/packages/no-such-package-zz/security?version=1.0.0", http.StatusNotFound},
		{"unknown package, text form", "/api/packages/no-such-package-zz/security.txt", http.StatusNotFound},
		{"oversized package name", "/api/packages/" + strings.Repeat("a", 9000) + "/security", http.StatusBadRequest},
	}
	for _, tc := range cases {
		if got := getStatus(router, tc.target); got != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, got, tc.want)
		}
	}

	if got := osvCalls(osvQ); got != 0 {
		t.Errorf("OSV requests = %d, want 0", got)
	}
	for _, key := range []string{"security:requests:9.9.9", "security:no-such-package-zz", "security:no-such-package-zz:1.0.0"} {
		if data, _, _ := store.Get(key, 0); data != nil {
			t.Errorf("cache row %q was written", key)
		}
	}
}

// Source: the brief's rule that ?version= is checked with pypi.ValidateVersion.
// A malformed version is refused on its shape alone, before PyPI is asked
// anything, so it costs the API no upstream request.
func TestSecurityHandlerRefusesMalformedVersionBeforeAskingPyPI(t *testing.T) {
	router, _, pypiHits, _ := securityServer(t)

	for _, target := range []string{
		"/api/packages/requests/security?version=../../etc",
		"/api/packages/requests/security?version=not%20a%20version",
		"/api/packages/requests/security.txt?version=" + strings.Repeat("9", 8000),
	} {
		if got := getStatus(router, target); got != http.StatusBadRequest {
			t.Errorf("GET %.60s = %d, want 400", target, got)
		}
	}
	if got := pypiHits.Load(); got != 0 {
		t.Errorf("PyPI requests for malformed versions = %d, want 0", got)
	}
}

func TestSecurityHandlerServesKnownVersionOnceThenFromCache(t *testing.T) {
	router, osvQ, _, _ := securityServer(t)

	for _, target := range []string{
		"/api/packages/requests/security?version=2.31.0",
		"/api/packages/Requests/security?version=2.31.0",
		"/api/packages/requests/security.txt?version=2.31.0",
	} {
		if got := getStatus(router, target); got != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", target, got)
		}
	}
	if got := osvCalls(osvQ); got != 1 {
		t.Errorf("OSV requests for 3 spellings of one request = %d, want 1", got)
	}
}

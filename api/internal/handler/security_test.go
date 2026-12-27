package handler_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

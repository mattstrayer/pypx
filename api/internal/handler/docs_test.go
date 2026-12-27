package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/goopy"
)

func TestDocsCacheKeyIncludesExtractorVersion(t *testing.T) {
	v := goopy.ExtractorVersion
	if got, want := handler.DocsCacheKey("HTTPX", "0.27.0"), fmt.Sprintf("docs:v%d:httpx:0.27.0", v); got != want {
		t.Errorf("DocsCacheKey = %q, want %q", got, want)
	}
	if got, want := handler.DocsErrKey("HTTPX", "0.27.0"), fmt.Sprintf("docs-err:v%d:httpx:0.27.0", v); got != want {
		t.Errorf("DocsErrKey = %q, want %q", got, want)
	}
	if got, want := handler.DiffTextKey("HTTPX", "1", "2"), fmt.Sprintf("diff:v%d:httpx:1:2", v); got != want {
		t.Errorf("DiffTextKey = %q, want %q", got, want)
	}
	if got, want := handler.DiffJSONKey("HTTPX", "1", "2"), fmt.Sprintf("diffjson:v%d:httpx:1:2", v); got != want {
		t.Errorf("DiffJSONKey = %q, want %q", got, want)
	}
	// An unversioned row written by an older build is never read.
	if handler.DocsCacheKey("httpx", "0.27.0") == "docs:httpx:0.27.0" {
		t.Error("docs key must differ from the unversioned key")
	}
}

func TestDocsHandlerGet(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping docs handler test (requires network)")
	}

	// Mock PyPI metadata server — goopy will download the real wheel from pypi.org.
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pypi/click/json" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"info":{"name":"click","version":"8.1.8"},"urls":[],"releases":{}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer pypiSrv.Close()

	sqliteCache, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	defer sqliteCache.Close()
	memCache := cache.NewMemoryCache(sqliteCache, 100)

	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	h := handler.NewDocsHandler(pypiClient, memCache)

	r := chi.NewRouter()
	r.Get("/api/packages/{name}/docs", h.Get)

	t.Run("returns docs for available package", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/packages/click/docs", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
		}
		var resp handler.DocsResponse
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.Available {
			t.Error("Available should be true")
		}
		if resp.Package != "click" {
			t.Errorf("Package = %q, want click", resp.Package)
		}
		if resp.Version != "8.1.8" {
			t.Errorf("Version = %q, want 8.1.8", resp.Version)
		}
		if len(resp.Modules) == 0 {
			t.Error("Modules should not be empty")
		}

		// Verify module structure has expected fields.
		foundFunc := false
		for _, mod := range resp.Modules {
			for _, fn := range mod.Functions {
				if fn.Name != "" && fn.Kind == "function" && fn.Signature != "" {
					foundFunc = true
					break
				}
			}
		}
		if !foundFunc {
			t.Error("expected at least one function with name, kind, and signature")
		}
	})

	t.Run("second request served from cache", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/packages/click/docs", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (expected cache hit)", w.Code)
		}
	})
}

func TestDocsHandlerPackageNotFound(t *testing.T) {
	// PyPI returns 404 for unknown packages.
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer pypiSrv.Close()

	sqliteCache, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	defer sqliteCache.Close()
	memCache := cache.NewMemoryCache(sqliteCache, 100)

	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	h := handler.NewDocsHandler(pypiClient, memCache)

	r := chi.NewRouter()
	r.Get("/api/packages/{name}/docs", h.Get)

	req := httptest.NewRequest(http.MethodGet, "/api/packages/nonexistent-pkg-xyz/docs", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestDocsHandlerUpstreamFailure(t *testing.T) {
	newHandlerAndRouter := func(t *testing.T, pypiSrv *httptest.Server) (*handler.DocsHandler, *chi.Mux) {
		t.Helper()
		sqliteCache, err := cache.New(":memory:")
		if err != nil {
			t.Fatalf("cache.New: %v", err)
		}
		t.Cleanup(func() { sqliteCache.Close() })
		memCache := cache.NewMemoryCache(sqliteCache, 100)

		pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
		h := handler.NewDocsHandler(pypiClient, memCache)

		r := chi.NewRouter()
		r.Get("/api/packages/{name}/docs", h.Get)
		r.Get("/api/packages/{name}/docs.txt", h.GetText)
		return h, r
	}

	t.Run("pypi 500 returns 502 not 404", func(t *testing.T) {
		pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer pypiSrv.Close()

		_, r := newHandlerAndRouter(t, pypiSrv)

		req := httptest.NewRequest(http.MethodGet, "/api/packages/somepkg/docs", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502; body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("pypi unreachable returns 502 not 404", func(t *testing.T) {
		pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		baseURL := pypiSrv.URL
		pypiSrv.Close() // connection refused for every subsequent request

		sqliteCache, err := cache.New(":memory:")
		if err != nil {
			t.Fatalf("cache.New: %v", err)
		}
		defer sqliteCache.Close()
		memCache := cache.NewMemoryCache(sqliteCache, 100)

		pypiClient := pypi.NewClient(pypi.WithBaseURL(baseURL))
		h := handler.NewDocsHandler(pypiClient, memCache)

		r := chi.NewRouter()
		r.Get("/api/packages/{name}/docs", h.Get)

		req := httptest.NewRequest(http.MethodGet, "/api/packages/somepkg/docs", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502; body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("docs.txt parity: pypi 500 returns 502", func(t *testing.T) {
		pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer pypiSrv.Close()

		_, r := newHandlerAndRouter(t, pypiSrv)

		req := httptest.NewRequest(http.MethodGet, "/api/packages/somepkg/docs.txt", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502; body: %s", w.Code, w.Body.String())
		}
	})
}

func TestDocsHandlerGetText(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"httpx","version":"0.27.0"},"urls":[],"releases":{}}`)
	}))
	defer pypiSrv.Close()

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	memCache := cache.NewMemoryCache(c, 100)

	// Seed the docs cache with a known DocsResponse so the handler skips goopy.
	docsJSON := []byte(`{"package":"httpx","version":"0.27.0","available":true,"modules":[{"name":"httpx","functions":[{"name":"get","kind":"function","signature":"def get(url: str) -> Response","docstring":"Send a GET request.","parameters":[{"name":"url","type":"str","description":"URL"}],"returns":{"type":"Response"}}],"classes":[{"name":"Client","kind":"class","signature":"class Client","docstring":"An HTTP client.","methods":[{"name":"get","kind":"method","signature":"def get(self, url: str) -> Response","docstring":"Send a GET from this client.","parameters":[{"name":"self"},{"name":"url","type":"str"}],"returns":{"type":"Response"}}]}],"exceptions":[]}]}`)
	if err := memCache.Set(handler.DocsCacheKey("httpx", "0.27.0"), docsJSON, 0); err != nil {
		t.Fatal(err)
	}

	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	h := handler.NewDocsHandler(pypiClient, memCache)

	r := chi.NewRouter()
	r.Get("/api/packages/{name}/docs.txt", h.GetText)

	// Full dump
	req := httptest.NewRequest("GET", "/api/packages/httpx/docs.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain prefix", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, "## httpx (module)") {
		t.Errorf("expected module heading, got:\n%s", body)
	}
	if !strings.Contains(body, "### httpx.Client") {
		t.Errorf("expected class heading, got:\n%s", body)
	}
	if !strings.Contains(body, "### httpx.get") {
		t.Errorf("expected function heading, got:\n%s", body)
	}

	// Prefix filter
	req2 := httptest.NewRequest("GET", "/api/packages/httpx/docs.txt?prefix=httpx.Client", nil)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != 200 {
		t.Fatalf("prefix status = %d", w2.Code)
	}
	body2 := w2.Body.String()
	if !strings.Contains(body2, "### httpx.Client") {
		t.Errorf("prefix output missing class: %s", body2)
	}
	// Top-level function "httpx.get" must NOT appear when prefix=httpx.Client.
	// Match a unique substring that proves the function block is absent (its heading line).
	if strings.Contains(body2, "### httpx.get —") {
		t.Errorf("prefix output should not include httpx.get top-level function: %s", body2)
	}
}

// None of the docs routes names a version, so a response must stay fresh for an
// hour at most. Audit finding P11 (perf-edge-cache-not-active): docs.txt,
// symbols.txt and docs/{symbol} sent "public, max-age=31536000, immutable" and
// the JSON routes sent no Cache-Control at all.
func TestDocsHandlerCacheControl(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"httpx","version":"0.27.0"},"urls":[],"releases":{}}`)
	}))
	defer pypiSrv.Close()

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	memCache := cache.NewMemoryCache(c, 100)

	docsJSON := []byte(`{"package":"httpx","version":"0.27.0","available":true,"modules":[{"name":"httpx","functions":[{"name":"get","kind":"function","signature":"def get(url: str) -> Response","docstring":"Send a GET request."}],"classes":[{"name":"Client","kind":"class","signature":"class Client","methods":[{"name":"get","kind":"method","signature":"def get(self) -> Response","docstring":"Send GET."}]}],"exceptions":[]}]}`)
	if err := memCache.Set(handler.DocsCacheKey("httpx", "0.27.0"), docsJSON, 0); err != nil {
		t.Fatal(err)
	}

	h := handler.NewDocsHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), memCache)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/docs", h.Get)
	r.Get("/api/packages/{name}/docs/status", h.GetStatus)
	r.Get("/api/packages/{name}/docs.txt", h.GetText)
	r.Get("/api/packages/{name}/docs/{symbol}", h.GetSymbol)
	r.Get("/api/packages/{name}/symbols.txt", h.GetSymbols)

	for _, path := range []string{
		"/api/packages/httpx/docs",
		"/api/packages/httpx/docs/status",
		"/api/packages/httpx/docs.txt",
		"/api/packages/httpx/docs/Client.get.txt",
		"/api/packages/httpx/symbols.txt",
	} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
			if got, want := w.Header().Get("Cache-Control"), "public, max-age=3600"; got != want {
				t.Errorf("Cache-Control = %q, want %q", got, want)
			}
		})
	}
}

func TestDocsHandlerGetSymbol(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"httpx","version":"0.27.0"},"urls":[],"releases":{}}`)
	}))
	defer pypiSrv.Close()

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	memCache := cache.NewMemoryCache(c, 100)

	docsJSON := []byte(`{"package":"httpx","version":"0.27.0","available":true,"modules":[{"name":"httpx","functions":[],"classes":[{"name":"Client","kind":"class","signature":"class Client","methods":[{"name":"get","kind":"method","signature":"def get(self) -> Response","docstring":"Send GET."}]}],"exceptions":[]}]}`)
	if err := memCache.Set(handler.DocsCacheKey("httpx", "0.27.0"), docsJSON, 0); err != nil {
		t.Fatal(err)
	}

	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	h := handler.NewDocsHandler(pypiClient, memCache)

	r := chi.NewRouter()
	r.Get("/api/packages/{name}/docs/{symbol}", h.GetSymbol)

	// Existing dotted symbol
	req := httptest.NewRequest("GET", "/api/packages/httpx/docs/Client.get.txt", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "### httpx.Client.get") {
		t.Errorf("expected symbol heading, got:\n%s", body)
	}
	if !strings.Contains(body, "Send GET.") {
		t.Errorf("expected docstring, got:\n%s", body)
	}

	// Missing symbol → 404
	req2 := httptest.NewRequest("GET", "/api/packages/httpx/docs/does.not.exist.txt", nil)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if w2.Code != 404 {
		t.Errorf("missing symbol status = %d, want 404", w2.Code)
	}
}

func TestDocsHandlerAliases(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"pkg","version":"1.0"},"urls":[],"releases":{}}`)
	}))
	defer pypiSrv.Close()

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	memCache := cache.NewMemoryCache(c, 100)

	docsJSON := []byte(`{"package":"pkg","version":"1.0","available":true,"modules":[
		{"name":"pkg","functions":[],"classes":[],"exceptions":[],"aliases":[{"name":"Frame","target":"pkg.core.frame.Frame"},{"name":"add","target":"pkg.core.add"},{"name":"both","target":"pkg.core.both"}]},
		{"name":"pkg.core","functions":[{"name":"both","kind":"function","signature":"def both()"}],"classes":[],"exceptions":[]},
		{"name":"pkg.core.frame","functions":[],"classes":[{"name":"Frame","kind":"class","signature":"class Frame","methods":[{"name":"head","kind":"method","signature":"def head(self)"}]}],"exceptions":[]},
		{"name":"pkg.strings","functions":[{"name":"own","kind":"function","signature":"def own()"}],"classes":[],"exceptions":[],"aliases":[{"name":"isalnum","target":"pkg.core.isalnum"},{"name":"own2","target":"pkg.core.own2"}]},
		{"name":"pkg.zed","functions":[{"name":"own2","kind":"function","signature":"def own2()"}],"classes":[],"exceptions":[]}]}`)
	if err := memCache.Set(handler.DocsCacheKey("pkg", "1.0"), docsJSON, 0); err != nil {
		t.Fatal(err)
	}

	h := handler.NewDocsHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), memCache)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/docs/{symbol}", h.GetSymbol)
	r.Get("/api/packages/{name}/symbols.txt", h.GetSymbols)

	for path, want := range map[string]string{
		"/api/packages/pkg/docs/pkg.Frame.txt":      "### pkg.core.frame.Frame",
		"/api/packages/pkg/docs/pkg.Frame.head.txt": "### pkg.core.frame.Frame.head",
		"/api/packages/pkg/symbols.txt":             "pkg.Frame\talias\t-> pkg.core.frame.Frame\n",
		// An alias whose target has no block answers with its name and target.
		"/api/packages/pkg/docs/pkg.strings.isalnum.txt": "### pkg.strings.isalnum -> pkg.core.isalnum\n",
		"/api/packages/pkg/docs/pkg.add.txt":             "### pkg.add -> pkg.core.add\n",
		"/api/packages/pkg/docs/isalnum.txt":             "### pkg.strings.isalnum -> pkg.core.isalnum\n",
		// The target's block wins over its alias, and a bare name prefers a symbol
		// with a block to an earlier alias that has none.
		"/api/packages/pkg/docs/pkg.both.txt": "### pkg.core.both — def both()",
		"/api/packages/pkg/docs/own2.txt":     "### pkg.zed.own2 — def own2()",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: status %d, want %q in:\n%s", path, w.Code, want, w.Body.String())
		}
	}

	// The module holding the attribute has no name for it, and a member of such an
	// alias does not exist.
	for _, path := range []string{"pkg.core.isalnum", "pkg.add.real", "nope"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/packages/pkg/docs/"+path+".txt", nil))
		if w.Code != 404 {
			t.Errorf("%s: status %d, want 404:\n%s", path, w.Code, w.Body.String())
		}
	}
}

func TestDocsHandlerGetSymbols(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"httpx","version":"0.27.0"},"urls":[],"releases":{}}`)
	}))
	defer pypiSrv.Close()

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	memCache := cache.NewMemoryCache(c, 100)

	docsJSON := []byte(`{"package":"httpx","version":"0.27.0","available":true,"modules":[{"name":"httpx","functions":[{"name":"get","kind":"function","signature":"def get(url) -> Response"}],"classes":[{"name":"Client","kind":"class","signature":"class Client","methods":[{"name":"get","kind":"method","signature":"def get(self) -> Response"}]}],"exceptions":[]}]}`)
	if err := memCache.Set(handler.DocsCacheKey("httpx", "0.27.0"), docsJSON, 0); err != nil {
		t.Fatal(err)
	}

	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	h := handler.NewDocsHandler(pypiClient, memCache)

	r := chi.NewRouter()
	r.Get("/api/packages/{name}/symbols.txt", h.GetSymbols)

	req := httptest.NewRequest("GET", "/api/packages/httpx/symbols.txt?q=client", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q", ct)
	}
	body := w.Body.String()
	if !strings.HasPrefix(body, "# path\tkind\tsignature\n") {
		t.Errorf("expected TSV header, got:\n%s", body)
	}
	if !strings.Contains(body, "httpx.Client\tclass") {
		t.Errorf("expected Client class line, got:\n%s", body)
	}
	if !strings.Contains(body, "httpx.Client.get\tmethod") {
		t.Errorf("expected Client.get method line, got:\n%s", body)
	}
	if strings.Contains(body, "httpx.get\t") {
		t.Errorf("httpx.get should not match q=client, got:\n%s", body)
	}
}

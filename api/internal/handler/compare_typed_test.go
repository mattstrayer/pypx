package handler_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/textfmt"
)

// wheelFixture is a wheel with the file list of the named release, so the
// py.typed lookup reads a real zip central directory.
func wheelFixture(t *testing.T, files ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		if _, err := zw.Create(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// PYPX-18 audit, P12: compare reported "stubs" for packages that ship py.typed
// because it only looked for a types-{name} package. Flask 3.0.3 ships
// flask/py.typed and types-flask also exists on PyPI; requests 2.32.3 ships no
// marker and types-requests exists; bottle 0.13.5 has neither.
func TestCompareHandler_TypedFollowsPyTypedBeforeStubs(t *testing.T) {
	wheels := map[string][]byte{
		"flask-3.0.3-py3-none-any.whl": wheelFixture(t,
			"flask/__init__.py", "flask/app.py", "flask/py.typed",
			"flask-3.0.3.dist-info/LICENSE.txt", "flask-3.0.3.dist-info/METADATA",
			"flask-3.0.3.dist-info/WHEEL", "flask-3.0.3.dist-info/RECORD"),
		"requests-2.32.3-py3-none-any.whl": wheelFixture(t,
			"requests/__init__.py", "requests/api.py",
			"requests-2.32.3.dist-info/METADATA", "requests-2.32.3.dist-info/WHEEL",
			"requests-2.32.3.dist-info/RECORD"),
		"bottle-0.13.5-py2.py3-none-any.whl": wheelFixture(t,
			"bottle.py", "bottle-0.13.5.dist-info/METADATA",
			"bottle-0.13.5.dist-info/WHEEL", "bottle-0.13.5.dist-info/RECORD"),
	}
	releases := map[string][2]string{
		"flask":    {"3.0.3", "flask-3.0.3-py3-none-any.whl"},
		"requests": {"2.32.3", "requests-2.32.3-py3-none-any.whl"},
		"bottle":   {"0.13.5", "bottle-0.13.5-py2.py3-none-any.whl"},
	}
	stubs := map[string]bool{"types-flask": true, "types-requests": true}

	var srvURL string
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if file, ok := strings.CutPrefix(r.URL.Path, "/wheels/"); ok {
			body, found := wheels[file]
			if !found {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				return
			}
			http.ServeContent(w, r, file, time.Time{}, bytes.NewReader(body))
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/pypi/"), "/json")
		if rel, ok := releases[name]; ok {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"info":{"name":%q,"version":%q,"summary":"x"},"urls":[`+
				`{"packagetype":"bdist_wheel","filename":%q,"url":"%s/wheels/%s","size":%d}],"releases":{}}`,
				name, rel[0], rel[1], srvURL, rel[1], len(wheels[rel[1]]))
			return
		}
		if stubs[name] {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"info":{"name":"stubs","version":"1.0"},"urls":[],"releases":{}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer pypiSrv.Close()
	srvURL = pypiSrv.URL

	osvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"vulns":[]}`)
	}))
	defer osvSrv.Close()

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	memCache := cache.NewMemoryCache(c, 100)
	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	osvClient := osv.NewClient(osv.WithBaseURL(osvSrv.URL))
	pkgHandler := handler.NewPackageHandler(pypiClient, memCache)
	h := handler.NewCompareHandler(pkgHandler, pypiClient, osvClient, idx)

	r := chi.NewRouter()
	r.Get("/api/compare", h.GetJSON)
	req := httptest.NewRequest("GET", "/api/compare?pkgs=flask,requests,bottle", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var in textfmt.CompareInput
	if err := json.NewDecoder(w.Body).Decode(&in); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range in.Packages {
		got[p.Name] = p.Typed
	}
	want := map[string]string{"flask": "yes", "requests": "stubs", "bottle": "no"}
	for name, typed := range want {
		if got[name] != typed {
			t.Errorf("%s: typed = %q, want %q", name, got[name], typed)
		}
	}
}

package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/enrichment"
	"github.com/pypx/api/internal/pypi"
)

func releaseFixture(t *testing.T, name, source string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "simple-migration", name+"-"+source+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The migration plan calls for parity with published versions and files, not
// with fileless legacy rows that the versions endpoint already hides. PyMySQL
// filed its 0.3 and 0.3_1 eggs under release 0.2, and setuptools' 0.6c4 .src.rpm
// is recorded as bdist_egg: the filename cannot say either, so PyPI's record wins.
func TestSimpleReleaseParity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		overrides int
	}{
		{"requests", 0}, {"typed-ast", 0}, {"numpy", 3}, {"pillow", 1}, {"types-requests", 0},
		{"pymysql", 2}, {"setuptools", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var index pypi.SimpleIndex
			var legacy pypi.PyPIResponse
			if err := json.Unmarshal(releaseFixture(t, tc.name, "simple"), &index); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(releaseFixture(t, tc.name, "json"), &legacy); err != nil {
				t.Fatal(err)
			}
			got, overrides, err := enrichment.SimpleToReleases(tc.name, &index, legacy.Releases)
			if err != nil {
				t.Fatal(err)
			}
			if overrides != tc.overrides {
				t.Errorf("JSON record replaced the filename for %d files, want %d", overrides, tc.overrides)
			}
			if diff := releaseDifference(legacy.Releases, got); diff != "" {
				t.Fatal(diff)
			}
			if tc.name == "requests" {
				// PyPI recorded the universal 2.0.0 wheel as Python 2.7. That label
				// stays while JSON sends it; without it the wheel's tag is read.
				wheelPython := func(releases map[string][]pypi.ReleaseFile) string {
					files := releases["2.0.0"]
					if i := slices.IndexFunc(files, func(f pypi.ReleaseFile) bool { return f.PackageType == "bdist_wheel" }); i >= 0 {
						return files[i].PythonVer
					}
					return ""
				}
				bare, _, err := enrichment.SimpleToReleases(tc.name, &index, nil)
				if err != nil {
					t.Fatal(err)
				}
				if with, without := wheelPython(got), wheelPython(bare); with != "2.7" || without != "py2.py3" {
					t.Errorf("2.0.0 wheel Python: %q with the JSON record, %q without, want 2.7 and py2.py3", with, without)
				}
				if _, exists := got["0.0.1"]; exists {
					t.Error("Simple does not list fileless requests 0.0.1")
				}
			}
		})
	}
}

func startReleaseRoutes(t *testing.T, store cache.Cacher, client *pypi.Client, source ReleaseSource) http.Handler {
	t.Helper()
	pkg := NewPackageHandler(client, store, WithReleaseSource(source))
	diff := NewDiffHandler(client, store, nil, nil, pkg)
	security := NewSecurityHandler(nil, store, pkg)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}", pkg.Serve)
	r.Get("/api/packages/{name}/versions", pkg.GetVersions)
	r.Get("/api/packages/{name}/versions/{version}/files", pkg.GetReleaseFileLinks)
	r.Get("/api/packages/{name}/diff", diff.GetJSON)
	r.Get("/api/packages/{name}/security", security.Get)
	return r
}

func releaseGET(handler http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// Package data must still work after PyPI stops including the deprecated key.
func TestSimpleReleaseRoutesWithoutReleasesKey(t *testing.T) {
	simple := releaseFixture(t, "requests", "simple")
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(releaseFixture(t, "requests", "json"), &metadata); err != nil {
		t.Fatal(err)
	}
	delete(metadata, "releases")
	body, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/simple/requests/":
			_, _ = w.Write(simple)
		case "/pypi/requests/json":
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	store, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	r := startReleaseRoutes(t, store, pypi.NewClient(pypi.WithBaseURL(upstream.URL)), ReleasesSimple)

	res := releaseGET(r, "/api/packages/requests")
	var page PackageResponse
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &page) != nil {
		t.Fatalf("package page: %d %s", res.Code, res.Body)
	}
	if page.Version != "2.34.2" || len(page.LatestFiles) != 2 || page.ReleaseCadence.LastReleasedAt != "2026-05-14T19:25:26Z" {
		t.Errorf("latest metadata or cadence changed: version %q, files %v, cadence %+v", page.Version, page.LatestFiles, page.ReleaseCadence)
	}

	res = releaseGET(r, "/api/packages/Requests/versions")
	var versions []VersionInfo
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &versions) != nil || len(versions) != 7 {
		t.Fatalf("versions: %d %s, want seven published versions", res.Code, res.Body)
	}
	yanked := slices.IndexFunc(versions, func(v VersionInfo) bool { return v.Version == "2.32.1" })
	if yanked < 0 || !versions[yanked].Yanked || versions[yanked].YankedReason != "Yanked due to conflicts with CVE-2024-35195 mitigation" {
		t.Fatalf("versions: requests 2.32.1 missing its yank: %s", res.Body)
	}
	v := versions[yanked]
	if v.InstallSize != 63711 || v.UploadTime != "2024-05-20T22:08:45.850542Z" || len(v.Files) != 2 {
		t.Errorf("requests 2.32.1 files or summary changed: %+v", v)
	}

	// The version check and the PEP 658 and 740 links read the same index.
	res = releaseGET(r, "/api/packages/requests/versions/2.34.2/files")
	want := `[{"filename":"requests-2.34.2-py3-none-any.whl",` +
		`"metadata_url":"https://files.pythonhosted.org/packages/a0/f4/c67b0b3f1b9245e8d266f0f112c500d50e5b4e83cb6f3b71b6528104182a/requests-2.34.2-py3-none-any.whl.metadata",` +
		`"provenance_url":"https://pypi.org/integrity/requests/2.34.2/requests-2.34.2-py3-none-any.whl/provenance"},` +
		`{"filename":"requests-2.34.2.tar.gz","provenance_url":"https://pypi.org/integrity/requests/2.34.2/requests-2.34.2.tar.gz/provenance"}]`
	if res.Code != 200 || res.Body.String() != want || res.Header().Get("Cache-Control") != "public, max-age=3600" {
		t.Errorf("file links: %d %q %s, want 200 fresh %s", res.Code, res.Header().Get("Cache-Control"), res.Body, want)
	}

	for _, tc := range []struct{ path, message string }{
		{"diff?from=2.32.3&to=2.32.99", "to version does not exist: 2.32.99"},
		{"security?version=0.0.1", "version does not exist: 0.0.1"},
	} {
		res := releaseGET(r, "/api/packages/requests/"+tc.path)
		if res.Code != 400 || strings.TrimSpace(res.Body.String()) != tc.message {
			t.Errorf("%s: %d %q, want 400 %q", tc.path, res.Code, res.Body, tc.message)
		}
	}
}

// A Simple API outage must not take the page down or hold the fallback at the
// edge for an hour. A recovered index should be shared by page and versions.
func TestSimpleReleaseFallbackAndRecovery(t *testing.T) {
	legacy, simple := releaseFixture(t, "requests", "json"), releaseFixture(t, "requests", "simple")
	var down atomic.Bool
	var attempts atomic.Int32
	down.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/simple/requests/":
			attempts.Add(1)
			if down.Load() {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			_, _ = w.Write(simple)
		case "/pypi/requests/json":
			_, _ = w.Write(legacy)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	store, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	client := pypi.NewClient(pypi.WithBaseURL(upstream.URL))
	const page = "/api/packages/requests"
	compare := releaseGET(startReleaseRoutes(t, store, client, ReleasesCompare), page)
	if compare.Code != 200 || compare.Header().Get("Cache-Control") != "public, max-age=3600" || attempts.Load() != 1 {
		t.Fatalf("compare must try Simple but leave the legacy page cacheable: %d %v (%d index requests)", compare.Code, compare.Header(), attempts.Load())
	}

	r := startReleaseRoutes(t, store, client, ReleasesSimple)
	fallback := releaseGET(r, page)
	if fallback.Code != 200 || fallback.Header().Get("Cache-Control") != "public, max-age=60" || !bytes.Equal(fallback.Body.Bytes(), compare.Body.Bytes()) {
		t.Fatalf("Simple outage must serve the same page for a minute only: %d %v %s", fallback.Code, fallback.Header(), fallback.Body)
	}
	down.Store(false)
	recovered := releaseGET(r, page)
	if recovered.Code != 200 || recovered.Header().Get("Cache-Control") != "public, max-age=3600" || !bytes.Equal(recovered.Body.Bytes(), fallback.Body.Bytes()) {
		t.Fatalf("recovery must reuse the same page response but allow caching: %d %v %s", recovered.Code, recovered.Header(), recovered.Body)
	}
	if versions := releaseGET(r, page+"/versions"); versions.Code != 200 || attempts.Load() != 3 {
		t.Errorf("versions did not reuse the recovered index: status %d, Simple requests %d, want 3 total", versions.Code, attempts.Load())
	}
}

// The docs worker opens no database, so in Simple mode its stub pick reads the
// project index directly, and keeps the JSON history while the index is down.
func TestSimpleReleasesWithoutCache(t *testing.T) {
	simple := releaseFixture(t, "types-requests", "simple")
	var legacy pypi.PyPIResponse
	if err := json.Unmarshal(releaseFixture(t, "types-requests", "json"), &legacy); err != nil {
		t.Fatal(err)
	}
	var down atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/simple/types-requests/":
			http.NotFound(w, r)
		case down.Load():
			http.Error(w, "bad gateway", http.StatusBadGateway)
		default:
			_, _ = w.Write(simple)
		}
	}))
	t.Cleanup(upstream.Close)
	reader := releaseReader{client: pypi.NewClient(pypi.WithBaseURL(upstream.URL)), source: ReleasesSimple}

	// No releases key from the JSON API: the index alone gives the pick.
	got, fresh := reader.read(t.Context(), "types-requests", nil)
	if v := resolveStubVersion(got, "2"); !fresh || v != "2.32.0.20250328" || len(got[v]) != 2 {
		t.Errorf("stub pick from the index: %q with %d files (fresh %v), want 2.32.0.20250328 with its wheel and sdist", v, len(got[v]), fresh)
	}

	down.Store(true)
	got, fresh = reader.read(t.Context(), "types-requests", legacy.Releases)
	if fresh || len(got) != len(legacy.Releases) || len(got["2.32.0.20250328"]) != 2 {
		t.Errorf("index outage: %d releases (fresh %v), want the %d JSON releases, not fresh", len(got), fresh, len(legacy.Releases))
	}
}

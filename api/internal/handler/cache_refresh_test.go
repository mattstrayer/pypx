package handler_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/conda"
	gh "github.com/pypx/api/internal/github"
	"github.com/pypx/api/internal/gitlab"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/stats"
)

// These tests cover the cache-refresh audit findings: handlers served rows past
// their TTL for ever, cached upstream failures as answers, and fetched once per
// visitor on a cold miss.

// eventually polls until cond holds, failing the test at the deadline.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// gatedCache closes reached once n Gets of key have returned, so a test can hold
// an upstream response until every concurrent visitor has missed the cache.
type gatedCache struct {
	cache.Cacher
	key     string
	n       int32
	seen    atomic.Int32
	reached chan struct{}
}

func newGatedCache(c cache.Cacher, key string, n int) *gatedCache {
	return &gatedCache{Cacher: c, key: key, n: int32(n), reached: make(chan struct{})}
}

func (g *gatedCache) Get(key string, ttl time.Duration) ([]byte, bool, error) {
	data, fresh, err := g.Cacher.Get(key, ttl)
	if key == g.key && g.seen.Add(1) == g.n {
		close(g.reached)
	}
	return data, fresh, err
}

const osvVuln = `{"vulns":[{"id":"GHSA-xxxx-yyyy-zzzz","summary":"Header injection","severity":[{"type":"CVSS_V3","score":"HIGH"}],"references":[{"url":"https://example.com/advisory"}]}]}`

// securityKey is the row the security handler keeps for requests 2.32.3, the
// latest release of the package securityRouter's PyPI stand-in serves.
const securityKey = "security:v2:requests:2.32.3"

func securityRouter(t *testing.T, osvURL string, c cache.Cacher) http.Handler {
	t.Helper()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"info":{"name":"requests","version":"2.32.3"},"urls":[],"releases":{}}`)
	}))
	t.Cleanup(pypiSrv.Close)
	pkg := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), c)
	h := handler.NewSecurityHandler(osv.NewClient(osv.WithBaseURL(osvURL)), c, pkg)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/security", h.Get)
	return r
}

// A security row past its 24-hour TTL is served at once with a short max-age,
// and OSV is asked again in the background.
func TestSecurityGet_StaleRowIsServedThenRefreshedFromOSV(t *testing.T) {
	var osvCalls atomic.Int32
	osvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		osvCalls.Add(1)
		fmt.Fprint(w, osvVuln)
	}))
	defer osvSrv.Close()

	c := handler.NewTTLCache()
	old := `{"package":"requests","vulns":[],"checked_at":"2026-12-01T00:00:00Z"}`
	c.Put(securityKey, []byte(old), 48*time.Hour)

	rec := serve(securityRouter(t, osvSrv.URL, c), "/api/packages/requests/security")

	if rec.Code != http.StatusOK || rec.Body.String() != old {
		t.Fatalf("response = %d %q, want the stale row %q", rec.Code, rec.Body.String(), old)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", got)
	}
	eventually(t, "the refreshed row", func() bool {
		return strings.Contains(string(c.Row(securityKey)), "GHSA-xxxx-yyyy-zzzz")
	})
	if osvCalls.Load() != 1 {
		t.Errorf("OSV calls = %d, want 1", osvCalls.Load())
	}
}

// Twenty visitors arriving at a cold cache cost one OSV query.
func TestSecurityGet_ColdMissStampedeAsksOSVOnce(t *testing.T) {
	var osvCalls atomic.Int32
	release := make(chan struct{})
	osvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		osvCalls.Add(1)
		<-release
		fmt.Fprint(w, osvVuln)
	}))
	defer osvSrv.Close()

	const visitors = 20
	c := newGatedCache(handler.NewTTLCache(), securityKey, visitors)
	r := securityRouter(t, osvSrv.URL, c)

	var wg sync.WaitGroup
	codes := make([]int, visitors)
	for i := range visitors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = serve(r, "/api/packages/requests/security").Code
		}()
	}
	<-c.reached
	close(release)
	wg.Wait()

	if osvCalls.Load() != 1 {
		t.Errorf("OSV calls = %d for %d visitors, want 1", osvCalls.Load(), visitors)
	}
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("visitor %d got %d", i, code)
		}
	}
}

// An OSV failure is an error to the visitor and leaves nothing behind, so the
// next visitor asks again.
func TestSecurityGet_OSVFailureIsNotCached(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	osvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, osvVuln)
	}))
	defer osvSrv.Close()

	c := handler.NewTTLCache()
	r := securityRouter(t, osvSrv.URL, c)

	if rec := serve(r, "/api/packages/requests/security"); rec.Code != http.StatusBadGateway {
		t.Fatalf("during the outage: status = %d, want 502", rec.Code)
	}
	if c.Wrote(securityKey) {
		t.Fatal("the failure was stored")
	}

	fail.Store(false)
	rec := serve(r, "/api/packages/requests/security")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "GHSA-xxxx-yyyy-zzzz") {
		t.Errorf("after recovery: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=86400" {
		t.Errorf("Cache-Control = %q, want the full day", got)
	}
}

func popularRouter(h *handler.PopularHandler) http.Handler {
	r := chi.NewRouter()
	r.Get("/api/popular", h.Get)
	return r
}

// A popular list past its 6-hour TTL is served, then rebuilt from the index.
func TestPopularGet_StaleRowIsServedThenRebuilt(t *testing.T) {
	idx := mustPopularIndex(t)
	if err := idx.UpsertBatch([]search.PackageEntry{
		{Name: "numpy", Summary: "Scientific computing", Downloads: 80_000_000},
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
	}); err != nil {
		t.Fatal(err)
	}
	c := handler.NewTTLCache()
	old := `[{"name":"left-pad","summary":"old","downloads":1}]`
	c.Put("popular:12", []byte(old), 7*time.Hour)

	rec := serve(popularRouter(handler.NewPopularHandler(idx, c)), "/api/popular")

	if rec.Body.String() != old {
		t.Fatalf("body = %q, want the stale list", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", got)
	}
	eventually(t, "the rebuilt list", func() bool {
		return strings.Contains(string(c.Row("popular:12")), "numpy")
	})
}

func statsRouter(srvURL string, c cache.Cacher) http.Handler {
	h := handler.NewStatsHandler(stats.NewClient(stats.WithBaseURL(srvURL)), c)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/stats", h.Get)
	return r
}

func mockPypiStats(calls *atomic.Int32, status *atomic.Int32) *httptest.Server {
	overall := generateDailyData([]string{"with_mirrors", "without_mirrors"}, 60, 100000)
	python := generateDailyData([]string{"3.12", "3.11"}, 60, 50000)
	system := generateDailyData([]string{"Linux", "Darwin"}, 60, 30000)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if s := int(status.Load()); s != http.StatusOK {
			http.Error(w, `{"message":"rate limited"}`, s)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/overall"):
			fmt.Fprintf(w, `{"package":"django","type":"overall","data":%s}`, overall)
		case strings.HasSuffix(r.URL.Path, "/python_minor"):
			fmt.Fprintf(w, `{"package":"django","type":"python_minor","data":%s}`, python)
		case strings.HasSuffix(r.URL.Path, "/system"):
			fmt.Fprintf(w, `{"package":"django","type":"system","data":%s}`, system)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestStatsGet_StaleRowIsServedThenRefreshed(t *testing.T) {
	var calls, status atomic.Int32
	status.Store(http.StatusOK)
	srv := mockPypiStats(&calls, &status)
	defer srv.Close()

	c := handler.NewTTLCache()
	old := `{"package":"django","period":"4w","downloads":[]}`
	c.Put("stats:django:4w", []byte(old), 30*time.Hour)

	rec := serve(statsRouter(srv.URL, c), "/api/packages/django/stats")

	if rec.Body.String() != old {
		t.Fatalf("body = %q, want the stale row", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", got)
	}
	eventually(t, "pypistats to be asked", func() bool { return calls.Load() >= 3 })
	eventually(t, "the refreshed row", func() bool { return string(c.Row("stats:django:4w")) != old })
}

// A pypistats rate limit on every call leaves nothing to chart. The API says the
// numbers are unavailable, which no browser or cache keeps, and stores nothing,
// so the next request asks pypistats again.
func TestStatsGet_RateLimitedAnswerIsNotStored(t *testing.T) {
	var calls, status atomic.Int32
	status.Store(http.StatusTooManyRequests)
	srv := mockPypiStats(&calls, &status)
	defer srv.Close()

	c := handler.NewTTLCache()
	r := statsRouter(srv.URL, c)

	rec := serve(r, "/api/packages/django/stats")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if c.Wrote("stats:django:4w") {
		t.Fatal("the rate-limited answer was stored")
	}

	status.Store(http.StatusOK)
	rec = serve(r, "/api/packages/django/stats")
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=86400" {
		t.Errorf("after recovery Cache-Control = %q, want the full day", got)
	}
	var body struct {
		Python []json.RawMessage `json:"python_versions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !c.Wrote("stats:django:4w") {
		t.Error("the complete answer was not stored")
	}
}

func extrasRouter(h *handler.ExtrasHandler) http.Handler {
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/extras", h.Get)
	return r
}

func TestExtrasGet_StaleRowIsServedThenRefreshed(t *testing.T) {
	var pypiCalls atomic.Int32
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pypiCalls.Add(1)
		http.NotFound(w, r)
	}))
	defer pypiSrv.Close()
	condaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"name":"requests","latest_version":"2.32.3"}`)
	}))
	defer condaSrv.Close()

	c := handler.NewTTLCache()
	old := `{"package":"requests","type_support":{"status":"none"}}`
	c.Put("extras:requests", []byte(old), 30*time.Hour)

	h := handler.NewExtrasHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), conda.NewClient(conda.WithBaseURL(condaSrv.URL)), nil, nil, c)
	rec := serve(extrasRouter(h), "/api/packages/requests/extras")

	if rec.Body.String() != old {
		t.Fatalf("body = %q, want the stale row", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", got)
	}
	eventually(t, "the refreshed row", func() bool {
		return strings.Contains(string(c.Row("extras:requests")), "2.32.3")
	})
	if pypiCalls.Load() == 0 {
		t.Error("the refresh never asked PyPI for stubs")
	}
}

// A conda-forge outage leaves the answer without its conda field. It is served
// but not stored for a day, and the next visitor gets the complete one.
func TestExtrasGet_UpstreamFailureIsNotCached(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer pypiSrv.Close()
	var condaDown atomic.Bool
	condaDown.Store(true)
	condaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if condaDown.Load() {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"name":"requests","latest_version":"2.32.3"}`)
	}))
	defer condaSrv.Close()

	c := handler.NewTTLCache()
	h := handler.NewExtrasHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), conda.NewClient(conda.WithBaseURL(condaSrv.URL)), nil, nil, c)
	r := extrasRouter(h)

	rec := serve(r, "/api/packages/requests/extras")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", got)
	}
	if c.Wrote("extras:requests") {
		t.Fatal("the answer built during the outage was stored")
	}

	condaDown.Store(false)
	rec = serve(r, "/api/packages/requests/extras")
	if !strings.Contains(rec.Body.String(), "2.32.3") {
		t.Errorf("after recovery body = %s, want the conda version", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=86400" {
		t.Errorf("after recovery Cache-Control = %q, want the full day", got)
	}
}

// A wheel that cannot be read once does not mark the version as untyped for good.
func TestExtrasGet_WheelReadFailureDoesNotPinUntyped(t *testing.T) {
	var wheelBuf bytes.Buffer
	zw := zip.NewWriter(&wheelBuf)
	for _, name := range []string{"typed_pkg-1.0.0.dist-info/METADATA", "typed_pkg/py.typed", "typed_pkg/__init__.py"} {
		if _, err := zw.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	wheel := wheelBuf.Bytes()

	var wheelDown atomic.Bool
	wheelDown.Store(true)
	var srvURL string
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pypi/typed-pkg/json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"info":{"name":"typed-pkg","version":"1.0.0"},"urls":[{"packagetype":"bdist_wheel","url":"%s/wheel.whl","filename":"typed_pkg-1.0.0-py3-none-any.whl","size":%d}],"releases":{}}`, srvURL, len(wheel))
		case "/wheel.whl":
			if wheelDown.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprint(len(wheel)))
				return
			}
			http.ServeContent(w, r, "wheel.whl", time.Time{}, bytes.NewReader(wheel))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pypiSrv.Close()
	srvURL = pypiSrv.URL
	condaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer condaSrv.Close()

	c := handler.NewTTLCache()
	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	pkg := handler.NewPackageHandler(pypiClient, c)
	h := handler.NewExtrasHandler(pypiClient, conda.NewClient(conda.WithBaseURL(condaSrv.URL)), nil, pkg, c)
	r := extrasRouter(h)

	rec := serve(r, "/api/packages/typed-pkg/extras")
	if c.Wrote("typed:typed-pkg:1.0.0") || c.Wrote("extras:typed-pkg") {
		t.Fatalf("a wheel that could not be read was stored as an answer: %s", rec.Body.String())
	}

	wheelDown.Store(false)
	rec = serve(r, "/api/packages/typed-pkg/extras")
	if !strings.Contains(rec.Body.String(), `"status":"typed"`) {
		t.Errorf("after recovery body = %s, want typed", rec.Body.String())
	}
	if string(c.Row("typed:typed-pkg:1.0.0")) != "1" {
		t.Errorf("typed row = %q, want 1", c.Row("typed:typed-pkg:1.0.0"))
	}
}

// A repository whose owner name GitHub did not give used to be stored for a day
// with the login as the name. The answer keeps the repo info without a name, is
// not stored, and the next visitor gets the name.
func TestExtrasGet_FailedOwnerNameIsNotCached(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/requests/json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"requests","version":"2.32.3","project_urls":{"Source":"https://github.com/psf/requests"}},"urls":[],"releases":{}}`)
	}))
	defer pypiSrv.Close()
	condaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer condaSrv.Close()
	var ownerDown atomic.Bool
	ownerDown.Store(true)
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/psf/requests":
			fmt.Fprint(w, `{"stargazers_count":52000,"owner":{"login":"psf","type":"Organization"}}`)
		case "/orgs/psf":
			if ownerDown.Load() {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			fmt.Fprint(w, `{"login":"psf","name":"Python Software Foundation"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()

	c := handler.NewTTLCache()
	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	pkg := handler.NewPackageHandler(pypiClient, c)
	h := handler.NewExtrasHandler(pypiClient, conda.NewClient(conda.WithBaseURL(condaSrv.URL)), gh.NewClient(gh.WithBaseURL(ghSrv.URL)), pkg, c)
	r := extrasRouter(h)
	owner := func(rec *httptest.ResponseRecorder) gh.RepoOwner {
		t.Helper()
		var body struct {
			RepoInfo *gh.RepoInfo `json:"repo_info"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.RepoInfo == nil {
			t.Fatalf("body = %s, want repo info (decode error %v)", rec.Body.String(), err)
		}
		return body.RepoInfo.Owner
	}

	rec := serve(r, "/api/packages/requests/extras")
	if got := owner(rec); got.Login != "psf" || got.DisplayName != "" {
		t.Errorf("during the outage owner = %+v, want login psf and no display name", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("during the outage Cache-Control = %q, want public, max-age=60", got)
	}
	if c.Wrote("extras:requests") {
		t.Fatal("the answer without the owner name was stored")
	}

	ownerDown.Store(false)
	rec = serve(r, "/api/packages/requests/extras")
	if got := owner(rec).DisplayName; got != "Python Software Foundation" {
		t.Errorf("after recovery display name = %q, want Python Software Foundation", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=86400" {
		t.Errorf("after recovery Cache-Control = %q, want the full day", got)
	}
}

func githubRateLimited(w http.ResponseWriter) {
	w.Header().Set("X-RateLimit-Remaining", "0")
	http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
}

func changelogRouter(ghURL, pypiURL string, c cache.Cacher) http.Handler {
	pkg := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiURL)), c)
	h := handler.NewChangelogHandler(gh.NewClient(gh.WithBaseURL(ghURL)), gitlab.NewClient(), c, pkg)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/changelog", h.Get)
	return r
}

const releasesJSON = `[{"tag_name":"v1.0.0","name":"Release 1.0","body":"## Changes\n- Fix foo","published_at":"2024-01-01T00:00:00Z","html_url":"https://github.com/owner/repo/releases/tag/v1.0.0"}]`

// A GitHub rate limit used to be read as "this repository has no releases" and
// the empty changelog was stored for seven days. It is now served but not
// stored, and the next visitor gets the real changelog.
func TestChangelogGet_GitHubRateLimitIsNotCached(t *testing.T) {
	var limited atomic.Bool
	limited.Store(true)
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limited.Load() {
			githubRateLimited(w)
			return
		}
		if r.URL.Path == "/repos/owner/repo/releases" {
			fmt.Fprint(w, releasesJSON)
			return
		}
		http.NotFound(w, r)
	}))
	defer ghSrv.Close()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, pypiResponse("https://github.com/owner/repo"))
	}))
	defer pypiSrv.Close()

	c := handler.NewTTLCache()
	r := changelogRouter(ghSrv.URL, pypiSrv.URL, c)

	rec := serve(r, "/api/packages/testpkg/changelog")
	if rec.Code != http.StatusOK {
		t.Fatalf("during the rate limit: status = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("during the rate limit: Cache-Control = %q, want public, max-age=60", got)
	}
	if c.Wrote("changelog:testpkg") {
		t.Fatal("the rate-limited changelog was stored")
	}

	// A new client stands for the same server a minute later, once the client's
	// pause after a rate limit has passed.
	limited.Store(false)
	rec = serve(changelogRouter(ghSrv.URL, pypiSrv.URL, c), "/api/packages/testpkg/changelog")
	var body struct {
		Source  string `json:"source"`
		Entries []any  `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Source != "github_releases" || len(body.Entries) != 1 {
		t.Errorf("after recovery: source=%q entries=%d, want github_releases with 1 entry", body.Source, len(body.Entries))
	}
	if !c.Wrote("changelog:testpkg") {
		t.Error("the complete changelog was not stored")
	}
}

// A releases request that fails for a passing reason leaves the changelog file
// to win. That answer is served but not stored, so the releases are found on the
// next visit instead of the file's entries sticking for a week.
func TestChangelogGet_FileWinningOverFailedReleasesIsNotCached(t *testing.T) {
	var releasesDown atomic.Bool
	releasesDown.Store(true)
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/releases":
			if releasesDown.Load() {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			fmt.Fprint(w, releasesJSON)
		case "/repos/owner/repo/contents":
			fmt.Fprint(w, `[{"name":"CHANGELOG.md","type":"file"}]`)
		case "/repos/owner/repo/contents/CHANGELOG.md":
			fmt.Fprint(w, "## [1.0.0] - 2024-01-01\nFixed stuff.\n\n## [0.9.0] - 2023-12-01\nBeta.\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, pypiResponse("https://github.com/owner/repo"))
	}))
	defer pypiSrv.Close()

	c := handler.NewTTLCache()
	r := changelogRouter(ghSrv.URL, pypiSrv.URL, c)
	source := func(rec *httptest.ResponseRecorder) string {
		var body struct {
			Source string `json:"source"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Source
	}

	rec := serve(r, "/api/packages/testpkg/changelog")
	if got := source(rec); got != "github_changelog_file" {
		t.Fatalf("while releases fail: source = %q, want github_changelog_file", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("while releases fail: Cache-Control = %q, want public, max-age=60", got)
	}
	if c.Wrote("changelog:testpkg") {
		t.Fatal("the file-only changelog was stored while releases were failing")
	}

	releasesDown.Store(false)
	if got := source(serve(r, "/api/packages/testpkg/changelog")); got != "github_releases" {
		t.Errorf("after releases recover: source = %q, want github_releases", got)
	}
}

// A repository with 50 tags and no releases or changelog file used to cost 63
// GitHub requests for one cold changelog: a probe per candidate file name and a
// compare per tag. The unauthenticated allowance is 60 an hour.
func TestChangelogGet_ColdBuildStaysWithinThirteenGitHubRequests(t *testing.T) {
	var releases, listings, files, tagLists, compares, other atomic.Int32
	var tagsJSON strings.Builder
	tagsJSON.WriteString("[")
	for i := 50; i >= 1; i-- {
		if i != 50 {
			tagsJSON.WriteString(",")
		}
		fmt.Fprintf(&tagsJSON, `{"name":"v1.%d.0","commit":{"sha":"%040d"}}`, i, i)
	}
	tagsJSON.WriteString("]")

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/owner/repo/releases":
			releases.Add(1)
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/repos/owner/repo/contents":
			listings.Add(1)
			fmt.Fprint(w, `[{"name":"README.md","type":"file"},{"name":"src","type":"dir"}]`)
		case strings.HasPrefix(r.URL.Path, "/repos/owner/repo/contents/"):
			files.Add(1)
			http.NotFound(w, r)
		case r.URL.Path == "/repos/owner/repo/tags":
			tagLists.Add(1)
			fmt.Fprint(w, tagsJSON.String())
		case strings.HasPrefix(r.URL.Path, "/repos/owner/repo/compare/"):
			compares.Add(1)
			fmt.Fprint(w, `{"commits":[{"commit":{"message":"Fix a bug","author":{"date":"2024-01-01T00:00:00Z"}}}]}`)
		default:
			other.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer ghSrv.Close()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, pypiResponse("https://github.com/owner/repo"))
	}))
	defer pypiSrv.Close()

	rec := serve(changelogRouter(ghSrv.URL, pypiSrv.URL, handler.NewTTLCache()), "/api/packages/testpkg/changelog")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	total := releases.Load() + listings.Load() + files.Load() + tagLists.Load() + compares.Load() + other.Load()
	t.Logf("GitHub requests: releases=%d listing=%d file=%d tags=%d compare=%d other=%d total=%d",
		releases.Load(), listings.Load(), files.Load(), tagLists.Load(), compares.Load(), other.Load(), total)
	if listings.Load() != 1 || files.Load() != 0 {
		t.Errorf("file lookup took %d listings and %d reads, want 1 and 0 for a repository without a changelog file", listings.Load(), files.Load())
	}
	if compares.Load() != 10 {
		t.Errorf("compare requests = %d, want the newest 10 tag pairs", compares.Load())
	}
	if total != 13 {
		t.Errorf("total GitHub requests = %d, want 13 (releases, one listing, tags, 10 compares)", total)
	}
}

// A visitor who closes the tab while GitHub is being asked used to leave an
// empty changelog stored for a week. The build now outlives the request.
func TestChangelogGet_CancelledRequestDoesNotLeaveAnEmptyChangelog(t *testing.T) {
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/owner/repo/releases" {
			http.NotFound(w, r)
			return
		}
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-release
		fmt.Fprint(w, releasesJSON)
	}))
	defer ghSrv.Close()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, pypiResponse("https://github.com/owner/repo"))
	}))
	defer pypiSrv.Close()

	c := handler.NewTTLCache()
	r := changelogRouter(ghSrv.URL, pypiSrv.URL, c)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/packages/testpkg/changelog", nil).WithContext(ctx))
	}()
	<-arrived
	cancel()
	<-done
	close(release)

	eventually(t, "the build to finish and be stored", func() bool { return c.Wrote("changelog:testpkg") })
	if row := string(c.Row("changelog:testpkg")); !strings.Contains(row, `"v1.0.0"`) && !strings.Contains(row, "1.0.0") {
		t.Errorf("stored changelog = %s, want the release", row)
	}
}

// Twenty visitors at a cold cache build the changelog once.
func TestChangelogGet_ColdMissStampedeBuildsOnce(t *testing.T) {
	var releaseCalls atomic.Int32
	release := make(chan struct{})
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/owner/repo/releases" {
			http.NotFound(w, r)
			return
		}
		releaseCalls.Add(1)
		<-release
		fmt.Fprint(w, releasesJSON)
	}))
	defer ghSrv.Close()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, pypiResponse("https://github.com/owner/repo"))
	}))
	defer pypiSrv.Close()

	const visitors = 20
	c := newGatedCache(handler.NewTTLCache(), "changelog:testpkg", visitors)
	r := changelogRouter(ghSrv.URL, pypiSrv.URL, c)

	var wg sync.WaitGroup
	for range visitors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			serve(r, "/api/packages/testpkg/changelog")
		}()
	}
	<-c.reached
	close(release)
	wg.Wait()

	if releaseCalls.Load() != 1 {
		t.Errorf("GitHub releases calls = %d for %d visitors, want 1", releaseCalls.Load(), visitors)
	}
}

// A package row built from a stale raw row would be stamped fresh for an hour
// with out-of-date metadata. A pkg miss over a stale raw row asks PyPI again.
func TestPackageGet_MissOverStaleRawRowFetchesFreshMetadata(t *testing.T) {
	var pypiCalls atomic.Int32
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pypiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"testpkg","version":"2.0.0","summary":"new"},"releases":{},"urls":[]}`)
	}))
	defer pypiSrv.Close()

	c := handler.NewTTLCache()
	c.Put("raw:testpkg", []byte(`{"info":{"name":"testpkg","version":"1.0.0","summary":"old"},"releases":{},"urls":[]}`), 3*time.Hour)

	h := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), c)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}", h.Get)

	rec := serve(r, "/api/packages/testpkg")

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "2.0.0") {
		t.Fatalf("response = %d %s, want the version PyPI serves now", rec.Code, rec.Body.String())
	}
	if pypiCalls.Load() != 1 {
		t.Errorf("PyPI calls = %d, want 1", pypiCalls.Load())
	}
	if !strings.Contains(string(c.Row("raw:testpkg")), "2.0.0") {
		t.Error("the raw row was not refreshed")
	}
}

// A package page past its hour is served at once while it is rebuilt, and is
// kept by browsers and edge caches for a minute, not for another hour.
func TestPackageGet_StaleRowIsServedWithAMinuteMaxAge(t *testing.T) {
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"testpkg","version":"2.0.0"},"releases":{},"urls":[]}`)
	}))
	defer pypiSrv.Close()

	c := handler.NewTTLCache()
	c.Put("pkg:testpkg", []byte(`{"name":"testpkg","version":"1.0.0"}`), 2*time.Hour)

	h := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), c)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}", h.Get)

	rec := serve(r, "/api/packages/testpkg")

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"version":"1.0.0"`) {
		t.Fatalf("response = %d %s, want the stale row", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", got)
	}
	// The refresh writes after the response; waiting for it keeps it from
	// outliving the PyPI stand-in.
	eventually(t, "the refreshed row", func() bool {
		return strings.Contains(string(c.Row("pkg:testpkg")), `"version":"2.0.0"`)
	})
}

// Every consumer of the raw row refreshes it, not only the package page: a
// stale raw row read through FetchPackage is rebuilt in the background.
func TestFetchPackage_StaleRawRowIsServedThenRefreshed(t *testing.T) {
	var pypiCalls atomic.Int32
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pypiCalls.Add(1)
		fmt.Fprint(w, `{"info":{"name":"testpkg","version":"2.0.0"},"releases":{},"urls":[]}`)
	}))
	defer pypiSrv.Close()

	c := handler.NewTTLCache()
	c.Put("raw:testpkg", []byte(`{"info":{"name":"testpkg","version":"1.0.0"},"releases":{},"urls":[]}`), 3*time.Hour)

	h := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), c)
	got, err := h.FetchPackage(context.Background(), "testpkg")
	if err != nil {
		t.Fatal(err)
	}
	if got.Info.Version != "1.0.0" {
		t.Errorf("served version = %q, want the stale 1.0.0 at once", got.Info.Version)
	}
	eventually(t, "the raw row to be refreshed", func() bool {
		return strings.Contains(string(c.Row("raw:testpkg")), "2.0.0")
	})
	if pypiCalls.Load() != 1 {
		t.Errorf("PyPI calls = %d, want 1", pypiCalls.Load())
	}
}

// A PyPI hiccup while the diff is built used to be stored in the diff row and
// sent with a one-year immutable header, so "could not fetch metadata" stayed
// for good. It is now served for five minutes and stored only when every
// section answered.
func TestDiffGet_TransientFailureIsNotStoredOrImmutable(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/pypi/httpx/json":
			fmt.Fprint(w, `{"info":{"name":"httpx","version":"0.28.1","project_urls":{}},"urls":[],"releases":{"0.26.0":[{}],"0.28.1":[{}]}}`)
		case "/pypi/httpx/0.26.0/json", "/pypi/httpx/0.28.1/json":
			if down.Load() {
				http.Error(w, "upstream hiccup", http.StatusServiceUnavailable)
				return
			}
			requires := "null"
			if strings.Contains(r.URL.Path, "0.28.1") {
				requires = `["anyio"]`
			}
			fmt.Fprintf(w, `{"info":{"name":"httpx","version":"x","requires_dist":%s},"urls":[],"releases":{}}`, requires)
		default:
			http.NotFound(w, r)
		}
	}))
	defer pypiSrv.Close()

	c := handler.NewTTLCache()
	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	pkg := handler.NewPackageHandler(pypiClient, c)
	docs := handler.NewDocsHandler(pypiClient, c)
	c.Put(handler.DocsCacheKey("httpx", "0.26.0"), []byte(docsJSON("0.26.0", "")), 0)
	c.Put(handler.DocsCacheKey("httpx", "0.28.1"), []byte(docsJSON("0.28.1", "")), 0)
	cl := handler.NewChangelogHandler(gh.NewClient(gh.WithBaseURL(pypiSrv.URL)), gitlab.NewClient(), c, pkg)
	h := handler.NewDiffHandler(pypiClient, c, docs, cl, pkg)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/diff.txt", h.Get)
	const target = "/api/packages/httpx/diff.txt?from=0.26.0&to=0.28.1"

	rec := serve(r, target)
	if !strings.Contains(rec.Body.String(), "could not fetch metadata") {
		t.Fatalf("during the outage the diff should say it could not fetch metadata:\n%s", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Errorf("during the outage Cache-Control = %q, want public, max-age=300", got)
	}
	if c.Wrote(handler.DiffTextKey("httpx", "0.26.0", "0.28.1")) {
		t.Fatal("the diff built during the outage was stored")
	}

	down.Store(false)
	rec = serve(r, target)
	if strings.Contains(rec.Body.String(), "could not fetch metadata") || !strings.Contains(rec.Body.String(), "+ added: anyio") {
		t.Errorf("after recovery the diff should list the dependency change:\n%s", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("after recovery Cache-Control = %q, want the immutable year", got)
	}
	if !c.Wrote(handler.DiffTextKey("httpx", "0.26.0", "0.28.1")) {
		t.Error("the complete diff was not stored")
	}
}

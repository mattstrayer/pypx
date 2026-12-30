package handler_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	gh "github.com/pypx/api/internal/github"
	"github.com/pypx/api/internal/gitlab"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
)

const (
	changelogKey = "changelog:testpkg"
	changelogURL = "/api/packages/testpkg/changelog"
)

// expireChangelog simulates the TTL passing without aging PyPI's cache or the
// validators. The refresh still has to write through to the real SQLite cache.
type expiringChangelog struct {
	cache.Cacher
	expired atomic.Bool
}

func (c *expiringChangelog) Get(key string, ttl time.Duration) ([]byte, bool, error) {
	b, fresh, err := c.Cacher.Get(key, ttl)
	return b, fresh && (key != changelogKey || !c.expired.Load()), err
}

func (c *expiringChangelog) Set(key string, b []byte, ttl time.Duration) error {
	if err := c.Cacher.Set(key, b, ttl); err != nil {
		return err
	}
	if key == changelogKey {
		c.expired.Store(false)
	}
	return nil
}

func TestChangelogGet_RevalidatesCachedForgeReads(t *testing.T) {
	for _, forge := range []string{"github", "gitlab"} {
		for _, source := range []string{"releases", "changelog_file", "tags"} {
			t.Run(forge+"/"+source, func(t *testing.T) {
				testChangelogRevalidation(t, forge, source)
			})
		}
	}
}

func testChangelogRevalidation(t *testing.T, forge, source string) {
	t.Helper()
	const date = "Mon, 04 Dec 2023 10:00:00 GMT"
	const newDate = "Tue, 05 Dec 2023 10:00:00 GMT"
	const oldNotes = "Original change"
	const newNotes = "New change"

	root, listing, file := "/repos/group/repo", "/contents", "/contents/Changelog.MD"
	tags, compare := "/tags", "/compare/v1.0.0...v1.1.0"
	tree := `[{"name":"Changelog.MD","type":"file"}]`
	commit := `{"commits":[{"commit":{"message":%q}}]}`
	release := `[{"tag_name":"v1.1.0","body":%q}]`
	if forge == "gitlab" {
		root, listing, file = "/api/v4/projects/group%2Frepo", "/repository/tree", "/repository/files/Changelog.MD/raw"
		tags, compare = "/repository/tags", "/repository/compare"
		tree = `[{"name":"Changelog.MD","type":"blob"}]`
		commit = `{"commits":[{"message":%q}]}`
		release = `[{"tag_name":"v1.1.0","description":%q}]`
	}
	contentPath := file
	switch source {
	case "tags":
		contentPath = compare
		tree = `[]`
	case "releases":
		contentPath = "/releases"
		tree = ""
	}
	var phase, requests, notModified, full atomic.Int32
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.EscapedPath(), root)
		stage := phase.Load()
		requests.Add(1)
		body := ""
		switch p {
		case "/releases":
			body = `[]`
		case listing:
			body = tree
		case tags:
			if source == "tags" {
				body = `[{"name":"v1.1.0"},{"name":"v1.0.0"}]`
			}
		}
		etag, modified := fmt.Sprintf(`W/"%s"`, p), date
		if p == contentPath {
			// The content endpoint supplies only Last-Modified. Its parent listing
			// remains unchanged even when the file or compare result changes.
			etag = ""
			notes := oldNotes
			if stage >= 2 {
				modified, notes = newDate, newNotes
			}
			switch source {
			case "tags":
				body = fmt.Sprintf(commit, notes)
			case "releases":
				body = fmt.Sprintf(release, notes)
			default:
				body = "## 1.1.0\n" + notes + "\n\n## 1.0.0\nInitial release"
			}
		}
		if body == "" {
			t.Errorf("unexpected %s request: %s", forge, r.URL)
			http.NotFound(w, r)
			return
		}
		var wantETag, wantDate string
		if stage > 0 {
			wantETag, wantDate = etag, modified
			if stage == 2 && p == contentPath {
				wantDate = date
			}
		}
		if got := r.Header.Get("If-None-Match"); got != wantETag {
			t.Errorf("%s phase %d If-None-Match = %q, want %q", p, stage, got, wantETag)
		}
		if got := r.Header.Get("If-Modified-Since"); got != wantDate {
			t.Errorf("%s phase %d If-Modified-Since = %q, want %q", p, stage, got, wantDate)
		}
		if stage == 4 && p == contentPath {
			full.Add(1)
			http.Error(w, "forge bot unavailable", http.StatusServiceUnavailable)
			return
		}
		if stage > 0 && r.Header.Get("If-None-Match") == etag && r.Header.Get("If-Modified-Since") == modified {
			notModified.Add(1)
			// Neither validator need be repeated on the 304.
			w.WriteHeader(http.StatusNotModified)
			return
		}
		full.Add(1)
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("Last-Modified", modified)
		fmt.Fprint(w, body)
	}))
	defer forgeSrv.Close()
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, pypiResponse("https://"+forge+".com/group/repo"))
	}))
	defer pypiSrv.Close()

	database := filepath.Join(t.TempDir(), "changelog.db")
	open := func() (*expiringChangelog, http.Handler, func()) {
		c, err := cache.New(database)
		if err != nil {
			t.Fatal(err)
		}
		expiring := &expiringChangelog{Cacher: c}
		pkg := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL)), expiring)
		h := handler.NewChangelogHandler(gh.NewClient(gh.WithBaseURL(forgeSrv.URL)), gitlab.NewClient(gitlab.WithBaseURL(forgeSrv.URL)), expiring, pkg)
		r := chi.NewRouter()
		r.Get("/api/packages/{name}/changelog", h.Get)
		return expiring, r, func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}
	}
	wantCalls := int32(3)
	switch source {
	case "tags":
		wantCalls = 4
	case "releases":
		wantCalls = 1
	}
	checkCounts := func(wantFull int32) {
		t.Helper()
		a, b, n := full.Swap(0), notModified.Swap(0), requests.Swap(0)
		if n != wantCalls || a != wantFull || b != wantCalls-wantFull {
			t.Fatalf("phase %d: requests = %d (%d full, %d unchanged), want %d (%d full, %d unchanged)", phase.Load(), n, a, b, wantCalls, wantFull, wantCalls-wantFull)
		}
		t.Logf("phase %d: %d forge requests, %d full and %d unchanged", phase.Load(), n, a, b)
	}

	initial := func() string {
		t.Helper()
		c, router, closeCold := open()
		defer closeCold()
		if source == "releases" {
			// A pre-existing release winner has no stored validators at upgrade.
			// Refresh it without starting speculative reads of the losing file.
			legacy := fmt.Sprintf(`{"package":"testpkg","source":"%s_releases","entries":[]}`, forge)
			if err := c.Set(changelogKey, []byte(legacy), time.Hour); err != nil {
				t.Fatal(err)
			}
			c.expired.Store(true)
			if got := serve(router, changelogURL).Body.String(); got != legacy {
				t.Fatalf("legacy response = %q, want %q", got, legacy)
			}
			eventually(t, "the refreshed legacy row", func() bool { return !c.expired.Load() })
		}
		fresh := serve(router, changelogURL)
		body := fresh.Body.String()
		if fresh.Code != http.StatusOK || !strings.Contains(body, oldNotes) || !strings.Contains(body, forge+"_"+source) || strings.Contains(body, "last_modified") {
			t.Fatalf("initial response = %d %s", fresh.Code, body)
		}
		checkCounts(wantCalls)
		return body
	}
	old := initial()

	refresh := func(stage int32, before string, wantNotes string, wantFull int32) string {
		t.Helper()
		// Reopen SQLite with new clients so validators cannot come from process memory.
		c, router, closeReopened := open()
		defer closeReopened()
		phase.Store(stage)
		c.expired.Store(true)
		stale := serve(router, changelogURL)
		if stale.Body.String() != before || stale.Header().Get("Cache-Control") != "public, max-age=60" {
			t.Fatalf("phase %d: stale response = %s %s", stage, stale.Header().Get("Cache-Control"), stale.Body.String())
		}
		eventually(t, "a fresh changelog row", func() bool { return !c.expired.Load() })
		fresh := serve(router, changelogURL)
		if fresh.Header().Get("Cache-Control") != "public, max-age=604800" || !strings.Contains(fresh.Body.String(), wantNotes) {
			t.Fatalf("phase %d: refreshed response = %s %s", stage, fresh.Header().Get("Cache-Control"), fresh.Body.String())
		}
		checkCounts(wantFull)
		return fresh.Body.String()
	}
	if got := refresh(1, old, oldNotes, 0); got != old {
		t.Fatal("all-304 refresh changed the cached response")
	}
	updated := refresh(2, old, newNotes, 1)
	if got := refresh(3, updated, newNotes, 0); got != updated {
		t.Fatal("refresh after a 200 did not keep the updated response")
	}

	if source != "tags" {
		return
	}
	phase.Store(4)
	c, router, closeReopened := open()
	defer closeReopened()
	c.expired.Store(true)
	if got := serve(router, changelogURL).Body.String(); got != updated {
		t.Fatalf("during upstream failure, body = %s, want the prior changelog", got)
	}
	eventually(t, "the failing forge refresh", func() bool { return requests.Load() == wantCalls })
	// Join any refresh still in flight without starting another forge refresh.
	entry, err := cache.Load(t.Context(), c, changelogKey, time.Hour, func(_ context.Context) (cache.Value, error) {
		return cache.Value{Partial: true}, nil
	}, cache.RefetchStale())
	if err != nil || entry.Fresh || string(entry.Data) != updated {
		t.Fatalf("after upstream failure, entry = %+v, err = %v; want the still-stale prior changelog", entry, err)
	}
	checkCounts(1)
}

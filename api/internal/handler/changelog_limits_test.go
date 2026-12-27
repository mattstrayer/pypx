package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/changelog"
	gh "github.com/pypx/api/internal/github"
	"github.com/pypx/api/internal/gitlab"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
)

// getChangelog serves a package whose GitHub repository answers with
// changelogFile for CHANGELOG.md, the only name its root listing holds, and
// nothing else, and returns the decoded changelog response.
func getChangelog(t *testing.T, changelogFile string) (source string, entries []changelog.Entry, bodyBytes int) {
	t.Helper()
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/contents":
			w.Write([]byte(`[{"name":"CHANGELOG.md","type":"file"}]`)) //nolint:errcheck
		case "/repos/owner/repo/contents/CHANGELOG.md":
			w.Write([]byte(changelogFile)) //nolint:errcheck
		case "/repos/owner/repo/releases", "/repos/owner/repo/tags":
			w.Write([]byte(`[]`)) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ghSrv.Close)
	pypiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(pypiResponse("https://github.com/owner/repo"))) //nolint:errcheck
	}))
	t.Cleanup(pypiSrv.Close)

	sqliteCache, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqliteCache.Close() })
	c := cache.NewMemoryCache(sqliteCache, 100)
	pypiClient := pypi.NewClient(pypi.WithBaseURL(pypiSrv.URL))
	h := handler.NewChangelogHandler(gh.NewClient(gh.WithBaseURL(ghSrv.URL)), gitlab.NewClient(), c, handler.NewPackageHandler(pypiClient, c))
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/changelog", h.Get)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/packages/testpkg/changelog", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %.200s", w.Code, w.Body.String())
	}
	var resp handler.ChangelogResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Source, resp.Entries, w.Body.Len()
}

// A 20 MiB CHANGELOG.md pushed the API's heap to 435 MiB in a 512 MB container.
// A file over the size cap is dropped as a source; the page gets no changelog
// from it rather than a cut-off one.
func TestChangelogGet_OversizedFileIsDropped(t *testing.T) {
	big := "## [1.1.0] - 2024-02-01\nnew\n\n## [1.0.0] - 2024-01-01\n" + strings.Repeat("x", changelog.MaxFileBytes)

	source, entries, size := getChangelog(t, big)

	if source != "none" || len(entries) != 0 {
		t.Errorf("source = %q with %d entries, want none with 0", source, len(entries))
	}
	if size > 1<<10 {
		t.Errorf("response is %d bytes, want a small empty answer", size)
	}
}

// A file under the cap still works, and an entry body that is huge is cut
// before it is rendered and encoded.
func TestChangelogGet_HugeEntryBodyIsCut(t *testing.T) {
	file := "## [1.1.0] - 2024-02-01\nnew\n\n## [1.0.0] - 2024-01-01\n" + strings.Repeat("line of release notes\n", 50000)
	if len(file) >= changelog.MaxFileBytes {
		t.Fatalf("fixture is %d bytes, want under the %d byte file cap", len(file), changelog.MaxFileBytes)
	}

	source, entries, size := getChangelog(t, file)

	if source != "github_changelog_file" || len(entries) != 2 {
		t.Fatalf("source = %q with %d entries, want github_changelog_file with 2", source, len(entries))
	}
	if entries[0].Version != "1.1.0" || entries[0].Body != "new" {
		t.Errorf("small entry changed: %+v", entries[0])
	}
	if !strings.HasSuffix(entries[1].Body, "[truncated]") {
		t.Errorf("1.0.0 body (%d bytes) was not cut", len(entries[1].Body))
	}
	if size > 200<<10 {
		t.Errorf("response is %d bytes, want the 1 MiB body cut well below that", size)
	}
}

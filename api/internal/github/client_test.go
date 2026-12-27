package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pypx/api/internal/changelog"
)

// ---------------------------------------------------------------------------
// ExtractGitHubRepo tests
// ---------------------------------------------------------------------------

func TestExtractGitHubRepo_SourceKey(t *testing.T) {
	urls := map[string]string{"Source": "https://github.com/psf/requests"}
	owner, repo, ok := ExtractGitHubRepo(urls)
	if !ok || owner != "psf" || repo != "requests" {
		t.Fatalf("got (%q, %q, %v), want (psf, requests, true)", owner, repo, ok)
	}
}

func TestExtractGitHubRepo_RepositoryKey(t *testing.T) {
	urls := map[string]string{"Repository": "https://github.com/pallets/flask"}
	owner, repo, ok := ExtractGitHubRepo(urls)
	if !ok || owner != "pallets" || repo != "flask" {
		t.Fatalf("got (%q, %q, %v), want (pallets, flask, true)", owner, repo, ok)
	}
}

func TestExtractGitHubRepo_SourceCodeKey(t *testing.T) {
	urls := map[string]string{"Source Code": "https://github.com/encode/httpx"}
	owner, repo, ok := ExtractGitHubRepo(urls)
	if !ok || owner != "encode" || repo != "httpx" {
		t.Fatalf("got (%q, %q, %v), want (encode, httpx, true)", owner, repo, ok)
	}
}

func TestExtractGitHubRepo_CaseInsensitiveKey(t *testing.T) {
	urls := map[string]string{"SOURCE CODE": "https://github.com/encode/httpx"}
	owner, repo, ok := ExtractGitHubRepo(urls)
	if !ok || owner != "encode" || repo != "httpx" {
		t.Fatalf("got (%q, %q, %v), want (encode, httpx, true)", owner, repo, ok)
	}
}

func TestExtractGitHubRepo_TrailingSlash(t *testing.T) {
	urls := map[string]string{"Source": "https://github.com/psf/requests/"}
	owner, repo, ok := ExtractGitHubRepo(urls)
	if !ok || owner != "psf" || repo != "requests" {
		t.Fatalf("got (%q, %q, %v), want (psf, requests, true)", owner, repo, ok)
	}
}

func TestExtractGitHubRepo_WithTreePath(t *testing.T) {
	urls := map[string]string{"Source": "https://github.com/psf/requests/tree/main"}
	owner, repo, ok := ExtractGitHubRepo(urls)
	if !ok || owner != "psf" || repo != "requests" {
		t.Fatalf("got (%q, %q, %v), want (psf, requests, true)", owner, repo, ok)
	}
}

func TestExtractGitHubRepo_DotGitSuffix(t *testing.T) {
	urls := map[string]string{"Source": "https://github.com/psf/requests.git"}
	owner, repo, ok := ExtractGitHubRepo(urls)
	if !ok || owner != "psf" || repo != "requests" {
		t.Fatalf("got (%q, %q, %v), want (psf, requests, true)", owner, repo, ok)
	}
}

func TestExtractGitHubRepo_NoGitHubURL(t *testing.T) {
	urls := map[string]string{"Homepage": "https://www.example.com"}
	_, _, ok := ExtractGitHubRepo(urls)
	if ok {
		t.Fatal("expected ok=false for non-GitHub URL")
	}
}

func TestExtractGitHubRepo_NilURLs(t *testing.T) {
	_, _, ok := ExtractGitHubRepo(nil)
	if ok {
		t.Fatal("expected ok=false for nil map")
	}
}

func TestExtractGitHubRepo_GitLabURL(t *testing.T) {
	urls := map[string]string{"Source": "https://gitlab.com/user/repo"}
	_, _, ok := ExtractGitHubRepo(urls)
	if ok {
		t.Fatal("expected ok=false for GitLab URL")
	}
}

func TestExtractGitHubRepo_FallbackScan(t *testing.T) {
	// None of the priority keys; value should still be found via fallback.
	urls := map[string]string{"Tracker": "https://github.com/psf/requests/issues"}
	owner, repo, ok := ExtractGitHubRepo(urls)
	if !ok || owner != "psf" || repo != "requests" {
		t.Fatalf("got (%q, %q, %v), want (psf, requests, true)", owner, repo, ok)
	}
}

// ---------------------------------------------------------------------------
// FetchReleases tests
// ---------------------------------------------------------------------------

func TestFetchReleases(t *testing.T) {
	payload := []map[string]string{
		{
			"tag_name":     "v1.2.3",
			"name":         "Release 1.2.3",
			"body":         "Bug fixes.",
			"published_at": "2024-01-15T10:00:00Z",
			"html_url":     "https://github.com/psf/requests/releases/tag/v1.2.3",
		},
		{
			"tag_name":     "1.0.0",
			"name":         "First release",
			"body":         "Initial.",
			"published_at": "2023-06-01T08:00:00Z",
			"html_url":     "https://github.com/psf/requests/releases/tag/1.0.0",
		},
	}
	body, _ := json.Marshal(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	releases, err := c.FetchReleases(context.Background(), "psf", "requests")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(releases) != 2 {
		t.Fatalf("want 2 releases, got %d", len(releases))
	}

	// v-prefix stripped
	if releases[0].Version != "1.2.3" {
		t.Errorf("want Version=1.2.3, got %q", releases[0].Version)
	}
	if releases[0].TagName != "v1.2.3" {
		t.Errorf("want TagName=v1.2.3, got %q", releases[0].TagName)
	}
	if releases[0].Title != "Release 1.2.3" {
		t.Errorf("want Title=%q, got %q", "Release 1.2.3", releases[0].Title)
	}
	if releases[0].Body != "Bug fixes." {
		t.Errorf("want Body=%q, got %q", "Bug fixes.", releases[0].Body)
	}
	if releases[0].PublishedAt != "2024-01-15T10:00:00Z" {
		t.Errorf("unexpected PublishedAt: %q", releases[0].PublishedAt)
	}
	if releases[0].URL != "https://github.com/psf/requests/releases/tag/v1.2.3" {
		t.Errorf("unexpected URL: %q", releases[0].URL)
	}

	// No leading v to strip — version equals tag_name
	if releases[1].Version != "1.0.0" {
		t.Errorf("want Version=1.0.0, got %q", releases[1].Version)
	}
	if releases[1].TagName != "1.0.0" {
		t.Errorf("want TagName=1.0.0, got %q", releases[1].TagName)
	}
}

func TestFetchReleasesWithToken(t *testing.T) {
	var gotAuthHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL), WithToken("ghp_testtoken"))
	_, err := c.FetchReleases(context.Background(), "psf", "requests")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "Bearer ghp_testtoken"
	if gotAuthHeader != want {
		t.Errorf("want Authorization=%q, got %q", want, gotAuthHeader)
	}
}

func TestFetchReleasesNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	releases, err := c.FetchReleases(context.Background(), "nobody", "nonexistent")
	if err != nil {
		t.Fatalf("expected no error on 404, got: %v", err)
	}
	if releases == nil {
		t.Fatal("expected non-nil empty slice, got nil")
	}
	if len(releases) != 0 {
		t.Fatalf("expected 0 releases, got %d", len(releases))
	}
}

func TestFetchReleasesForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	releases, err := c.FetchReleases(context.Background(), "private", "repo")
	if err != nil {
		t.Fatalf("expected no error on 403, got: %v", err)
	}
	if len(releases) != 0 {
		t.Fatalf("expected 0 releases, got %d", len(releases))
	}
}

// ---------------------------------------------------------------------------
// FetchRepoInfo tests
// ---------------------------------------------------------------------------

func TestFetchRepoInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/psf/requests":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"stargazers_count": 52000,
				"forks_count": 9500,
				"open_issues_count": 180,
				"pushed_at": "2025-03-01T10:00:00Z",
				"owner": {
					"login": "psf",
					"type": "Organization",
					"avatar_url": "https://avatars.githubusercontent.com/u/1"
				}
			}`)
		case "/orgs/psf":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"login": "psf", "name": "Python Software Foundation"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	info, err := c.FetchRepoInfo(context.Background(), "psf", "requests")
	if err != nil {
		t.Fatalf("FetchRepoInfo() error: %v", err)
	}
	if info == nil {
		t.Fatal("FetchRepoInfo() returned nil, want non-nil")
	}
	if info.Stars != 52000 {
		t.Errorf("Stars = %d, want 52000", info.Stars)
	}
	if info.Owner.Login != "psf" {
		t.Errorf("Owner.Login = %q, want %q", info.Owner.Login, "psf")
	}
	if info.Owner.DisplayName != "Python Software Foundation" {
		t.Errorf("Owner.DisplayName = %q, want %q", info.Owner.DisplayName, "Python Software Foundation")
	}
	if !info.Owner.IsOrg {
		t.Error("Owner.IsOrg should be true for Organization type")
	}
}

func TestFetchRepoInfoNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	info, err := c.FetchRepoInfo(context.Background(), "missing", "repo")
	if err != nil {
		t.Fatalf("FetchRepoInfo() on 404 should not error: %v", err)
	}
	if info != nil {
		t.Errorf("FetchRepoInfo() on 404 should return nil, got %+v", info)
	}
}

func TestFetchRepoInfoUserOwner(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/kennethreitz/requests":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"stargazers_count": 1000,
				"forks_count": 200,
				"open_issues_count": 10,
				"pushed_at": "2024-01-01T00:00:00Z",
				"owner": {
					"login": "kennethreitz",
					"type": "User",
					"avatar_url": "https://avatars.githubusercontent.com/u/119893"
				}
			}`)
		case "/users/kennethreitz":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"login": "kennethreitz", "name": "Kenneth Reitz"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	info, err := c.FetchRepoInfo(context.Background(), "kennethreitz", "requests")
	if err != nil {
		t.Fatalf("FetchRepoInfo() error: %v", err)
	}
	if info.Owner.IsOrg {
		t.Error("Owner.IsOrg should be false for User type")
	}
	if info.Owner.DisplayName != "Kenneth Reitz" {
		t.Errorf("DisplayName = %q, want Kenneth Reitz", info.Owner.DisplayName)
	}
}

func TestFetchRawFile_ReturnsContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/owner/repo/contents/CHANGELOG.md" {
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "## 1.0.0\nSome content")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	content, filename, err := c.FetchRawFile(context.Background(), "owner", "repo", []string{"CHANGELOG.md", "CHANGES.md"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if filename != "CHANGELOG.md" {
		t.Errorf("filename = %q, want CHANGELOG.md", filename)
	}
	if content != "## 1.0.0\nSome content" {
		t.Errorf("content = %q", content)
	}
}

func TestFetchRawFile_TriesFallbackNames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/owner/repo/contents/CHANGES.md" {
			fmt.Fprint(w, "## 1.0.0\nfound it")
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	content, filename, err := c.FetchRawFile(context.Background(), "owner", "repo", []string{"CHANGELOG.md", "CHANGES.md"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if filename != "CHANGES.md" {
		t.Errorf("filename = %q, want CHANGES.md", filename)
	}
	_ = content
}

func TestFetchRawFile_NoneFound_ReturnsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	content, filename, err := c.FetchRawFile(context.Background(), "owner", "repo", []string{"CHANGELOG.md"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if content != "" || filename != "" {
		t.Errorf("expected empty result, got content=%q filename=%q", content, filename)
	}
}

// GitHub's contents API serves raw files up to 100 MB, and any package can name
// a repository holding one. A file over the cap is refused, not truncated, and
// the client does not go on to fetch the next candidate name.
func TestFetchRawFile_OversizedFileIsRefused(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/repos/owner/repo/contents/CHANGELOG.md" {
			fmt.Fprint(w, strings.Repeat("x", changelog.MaxFileBytes+1))
			return
		}
		fmt.Fprint(w, "## 1.0.0\nsmall")
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	content, filename, err := c.FetchRawFile(context.Background(), "owner", "repo", []string{"CHANGELOG.md", "CHANGES.md"})

	if !errors.Is(err, changelog.ErrFileTooLarge) {
		t.Fatalf("err = %v, want ErrFileTooLarge", err)
	}
	if content != "" || filename != "" {
		t.Errorf("got content of %d bytes and filename %q, want none", len(content), filename)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("client made %d requests, want 1 (no fallback to CHANGES.md)", n)
	}
}

func TestFetchTags_ReturnsSortedVersionTags(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/owner/repo/tags" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[
				{"name":"v1.2.0","commit":{"sha":"abc"}},
				{"name":"not-a-version","commit":{"sha":"xyz"}},
				{"name":"v1.1.0","commit":{"sha":"def"}}
			]`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	tags, err := c.FetchTags(context.Background(), "owner", "repo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tags) != 2 {
		t.Fatalf("expected 2 tags, got %d: %+v", len(tags), tags)
	}
	if tags[0].Name != "v1.2.0" {
		t.Errorf("tags[0].Name = %q, want v1.2.0", tags[0].Name)
	}
}

func TestFetchCompare_ReturnsCommitMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/owner/repo/compare/v1.1.0...v1.2.0" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"commits": [
					{"commit":{"message":"Fix unicode handling","author":{"date":"2024-03-15T10:00:00Z"}}},
					{"commit":{"message":"Merge pull request #1","author":{"date":"2024-03-15T11:00:00Z"}}},
					{"commit":{"message":"Add new feature","author":{"date":"2024-03-15T12:00:00Z"}}}
				]
			}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	messages, headDate, err := c.FetchCompare(context.Background(), "owner", "repo", "v1.1.0", "v1.2.0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected 2 messages (merge filtered), got %d: %v", len(messages), messages)
	}
	if messages[0] != "Fix unicode handling" {
		t.Errorf("messages[0] = %q", messages[0])
	}
	if headDate != "2024-03-15T12:00:00Z" {
		t.Errorf("headDate = %q, want 2024-03-15T12:00:00Z", headDate)
	}
}

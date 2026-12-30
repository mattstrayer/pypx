package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// A failed owner lookup used to put the login where the display name belongs,
// and the repo info holding it was cached for a day. The name is left empty and
// the failure is reported beside the rest of the info.
func TestFetchRepoInfo_FailedOwnerLookupLeavesDisplayNameEmpty(t *testing.T) {
	cases := []struct {
		name  string
		owner http.HandlerFunc
	}{
		{"rate limited", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
		}},
		{"server error", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "bad gateway", http.StatusBadGateway)
		}},
		{"undecodable answer", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "<html>unicorn</html>")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/psf/requests":
					fmt.Fprint(w, `{"stargazers_count":52000,"owner":{"login":"psf","type":"Organization"}}`)
				case "/orgs/psf":
					tc.owner(w, r)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			info, err := NewClient(WithBaseURL(srv.URL)).FetchRepoInfo(context.Background(), "psf", "requests")

			if !errors.Is(err, ErrOwnerNameUnavailable) {
				t.Errorf("error = %v, want ErrOwnerNameUnavailable", err)
			}
			if info == nil {
				t.Fatal("info = nil, want the repository's info")
			}
			if info.Stars != 52000 || info.Owner.Login != "psf" {
				t.Errorf("info = %+v, want 52000 stars and login psf", info)
			}
			if info.Owner.DisplayName != "" {
				t.Errorf("DisplayName = %q, want empty", info.Owner.DisplayName)
			}
		})
	}
}

func TestFetchRawFile_ReturnsContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/contents":
			fmt.Fprint(w, `[{"name":"README.md","type":"file"},{"name":"CHANGELOG.md","type":"file"}]`)
		case "/repos/owner/repo/contents/CHANGELOG.md":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "## 1.0.0\nSome content")
		default:
			http.NotFound(w, r)
		}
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
		switch r.URL.Path {
		case "/repos/owner/repo/contents":
			fmt.Fprint(w, `[{"name":"CHANGES.md","type":"file"}]`)
		case "/repos/owner/repo/contents/CHANGES.md":
			fmt.Fprint(w, "## 1.0.0\nfound it")
		default:
			http.NotFound(w, r)
		}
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
		switch r.URL.Path {
		case "/repos/owner/repo/contents":
			fmt.Fprint(w, `[{"name":"CHANGELOG.md","type":"file"},{"name":"CHANGES.md","type":"file"}]`)
		case "/repos/owner/repo/contents/CHANGELOG.md":
			fmt.Fprint(w, strings.Repeat("x", changelog.MaxFileBytes+1))
		default:
			fmt.Fprint(w, "## 1.0.0\nsmall")
		}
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
	if n := requests.Load(); n != 2 {
		t.Errorf("client made %d requests, want 2 (the listing and CHANGELOG.md, no fallback to CHANGES.md)", n)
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

// ---------------------------------------------------------------------------
// Rate limits and call counts
// ---------------------------------------------------------------------------

// rateLimitedServer answers every request the way GitHub does once an
// unauthenticated address has used its 60 requests an hour.
func rateLimitedServer(calls *atomic.Int32, status int, extra map[string]string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-RateLimit-Limit", "60")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(20*time.Minute).Unix(), 10))
		for k, v := range extra {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, `{"message":"API rate limit exceeded for 203.0.113.7. (But here's the good news: Authenticated requests get a higher rate limit.)","documentation_url":"https://docs.github.com/rest/overview/resources-in-the-rest-api#rate-limiting"}`)
	}))
}

// Source: the cache-refresh audit. A 403 with no requests left was read as "no
// releases", and the empty changelog was cached for a week.
func TestRateLimit_IsAnErrorOnEveryCall(t *testing.T) {
	calls := []struct {
		name string
		call func(c *Client) error
	}{
		{"releases", func(c *Client) error { _, err := c.FetchReleases(context.Background(), "o", "r"); return err }},
		{"repo info", func(c *Client) error { _, err := c.FetchRepoInfo(context.Background(), "o", "r"); return err }},
		{"contents", func(c *Client) error {
			_, _, err := c.FetchRawFile(context.Background(), "o", "r", []string{"CHANGELOG.md"})
			return err
		}},
		{"tags", func(c *Client) error { _, err := c.FetchTags(context.Background(), "o", "r"); return err }},
		{"compare", func(c *Client) error {
			_, _, err := c.FetchCompare(context.Background(), "o", "r", "v1", "v2")
			return err
		}},
	}
	statuses := []struct {
		name   string
		status int
		extra  map[string]string
	}{
		{"403 with no requests left", http.StatusForbidden, nil},
		{"403 secondary limit", http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "12", "Retry-After": "30"}},
		{"429", http.StatusTooManyRequests, map[string]string{"Retry-After": "30"}},
	}
	for _, st := range statuses {
		for _, tc := range calls {
			t.Run(st.name+"/"+tc.name, func(t *testing.T) {
				var n atomic.Int32
				srv := rateLimitedServer(&n, st.status, st.extra)
				defer srv.Close()
				if err := tc.call(NewClient(WithBaseURL(srv.URL))); !errors.Is(err, ErrRateLimited) {
					t.Errorf("err = %v, want ErrRateLimited", err)
				}
			})
		}
	}
}

// Once GitHub says the limit is spent, later calls fail at once without asking
// again until the reset time it named.
func TestRateLimit_PausesLaterCallsUntilReset(t *testing.T) {
	var n atomic.Int32
	srv := rateLimitedServer(&n, http.StatusForbidden, nil)
	defer srv.Close()
	c := NewClient(WithBaseURL(srv.URL))

	if _, err := c.FetchReleases(context.Background(), "o", "r"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("first call: %v", err)
	}
	if _, err := c.FetchTags(context.Background(), "o", "r"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("second call: %v", err)
	}
	if _, _, err := c.FetchRawFile(context.Background(), "o", "r", []string{"CHANGELOG.md"}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("third call: %v", err)
	}
	if n.Load() != 1 {
		t.Errorf("requests reaching GitHub = %d, want 1", n.Load())
	}
}

// A 403 that is not a rate limit still means "this repository is not
// accessible", which is an answer and may be cached.
func TestForbiddenWithoutRateLimitIsStillEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "41")
		http.Error(w, `{"message":"Repository access blocked"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	c := NewClient(WithBaseURL(srv.URL))

	if releases, err := c.FetchReleases(context.Background(), "o", "r"); err != nil || len(releases) != 0 {
		t.Errorf("releases = %v, %v, want none and no error", releases, err)
	}
	if tags, err := c.FetchTags(context.Background(), "o", "r"); err != nil || len(tags) != 0 {
		t.Errorf("tags = %v, %v, want none and no error", tags, err)
	}
	if info, err := c.FetchRepoInfo(context.Background(), "o", "r"); err != nil || info != nil {
		t.Errorf("repo info = %v, %v, want nil and no error", info, err)
	}
	if content, name, err := c.FetchRawFile(context.Background(), "o", "r", []string{"CHANGELOG.md"}); err != nil || content != "" || name != "" {
		t.Errorf("raw file = %q, %q, %v, want nothing and no error", content, name, err)
	}
}

func TestFetchTags_ServerErrorIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer srv.Close()

	tags, err := NewClient(WithBaseURL(srv.URL)).FetchTags(context.Background(), "o", "r")
	if err == nil {
		t.Errorf("tags = %v, nil error; a 502 must not read as 'no tags'", tags)
	}
}

// Twelve candidate names used to cost up to twelve requests. One listing and one
// file read is two, and the listing may differ in case from the candidates.
func TestFetchRawFile_ListsOnceAndMatchesCaseInsensitively(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		switch r.URL.EscapedPath() {
		case "/repos/pallets/click/contents":
			fmt.Fprint(w, `[{"name":"docs","type":"dir"},{"name":"CHANGES.rst","type":"file"},{"name":"README.rst","type":"file"}]`)
		case "/repos/pallets/click/contents/CHANGES.rst":
			fmt.Fprint(w, "Version 8.1.7\n-------------\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	candidates := []string{"CHANGELOG.md", "CHANGELOG", "Changes.rst", "HISTORY.md", "NEWS.md"}
	content, name, err := NewClient(WithBaseURL(srv.URL)).FetchRawFile(context.Background(), "pallets", "click", candidates)
	if err != nil {
		t.Fatal(err)
	}
	if name != "CHANGES.rst" || content == "" {
		t.Errorf("got %q (%d bytes), want CHANGES.rst", name, len(content))
	}
	if len(paths) != 2 {
		t.Errorf("requests = %v, want exactly the listing and the file", paths)
	}
}

func TestFetchRawFile_NoMatchCostsOneRequest(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		fmt.Fprint(w, `[{"name":"README.md","type":"file"},{"name":"CHANGELOG.md","type":"dir"}]`)
	}))
	defer srv.Close()

	content, name, err := NewClient(WithBaseURL(srv.URL)).FetchRawFile(context.Background(), "o", "r", []string{"CHANGELOG.md", "HISTORY.md"})
	if err != nil || content != "" || name != "" {
		t.Errorf("got %q %q %v, want nothing (a directory named CHANGELOG.md is not a file)", content, name, err)
	}
	if n.Load() != 1 {
		t.Errorf("requests = %d, want 1", n.Load())
	}
}

// A file name comes from the repository's own listing, so it is escaped as one
// path segment and cannot reach another endpoint.
func TestFetchRawFile_EscapesTheListedName(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() == "/repos/o/r/contents" {
			fmt.Fprint(w, `[{"name":"CHANGELOG.md?x=1#y","type":"file"}]`)
			return
		}
		got = r.URL.EscapedPath()
		fmt.Fprint(w, "body")
	}))
	defer srv.Close()

	if _, _, err := NewClient(WithBaseURL(srv.URL)).FetchRawFile(context.Background(), "o", "r", []string{"changelog.md?x=1#y"}); err != nil {
		t.Fatal(err)
	}
	if got != "/repos/o/r/contents/CHANGELOG.md%3Fx=1%23y" {
		t.Errorf("file path = %q", got)
	}
}

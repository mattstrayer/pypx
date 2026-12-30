package gitlab_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pypx/api/internal/changelog"
	"github.com/pypx/api/internal/circuitbreaker"
	"github.com/pypx/api/internal/gitlab"
)

func TestExtractGitLabRepo(t *testing.T) {
	tests := []struct {
		name        string
		projectURLs map[string]string
		wantPath    string
		wantOK      bool
	}{
		{
			name:        "source key with gitlab URL",
			projectURLs: map[string]string{"Source": "https://gitlab.com/user/myproject"},
			wantPath:    "user/myproject",
			wantOK:      true,
		},
		{
			name:        "repository key case insensitive",
			projectURLs: map[string]string{"repository": "https://gitlab.com/group/sub/project"},
			wantPath:    "group/sub/project",
			wantOK:      true,
		},
		{
			name:        "github URL not matched",
			projectURLs: map[string]string{"Source": "https://github.com/user/repo"},
			wantPath:    "",
			wantOK:      false,
		},
		{
			name:        "no URLs",
			projectURLs: map[string]string{},
			wantPath:    "",
			wantOK:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, _, ok := gitlab.ExtractGitLabRepo(tt.projectURLs)
			if ok != tt.wantOK {
				t.Errorf("ok = %v, want %v", ok, tt.wantOK)
			}
			if path != tt.wantPath {
				t.Errorf("path = %q, want %q", path, tt.wantPath)
			}
		})
	}
}

func TestGitLabClient_FetchReleases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.RawPath
		if rawPath == "" {
			rawPath = r.URL.Path
		}
		if rawPath == "/api/v4/projects/user%2Frepo/releases" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[
				{"tag_name":"v1.0.0","name":"Release 1.0.0","description":"Some notes","released_at":"2024-01-01T00:00:00Z"}
			]`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))
	releases, err := c.FetchReleases(context.Background(), "user/repo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(releases) != 1 {
		t.Fatalf("expected 1 release, got %d", len(releases))
	}
	if releases[0].Version != "1.0.0" {
		t.Errorf("Version = %q, want 1.0.0", releases[0].Version)
	}
}

func TestGitLabClient_MissingChangelogUsesOneTreeRequest(t *testing.T) {
	var requests, trees atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.EscapedPath() == "/api/v4/projects/group%2Fsub%2Frepo/repository/tree" {
			trees.Add(1)
			fmt.Fprint(w, `[{"name":"README.md","type":"blob"}]`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))
	entries, err := gitlab.NewFileSource(c, "group/sub/repo").Fetch(t.Context())
	if err != nil || len(entries) != 0 {
		t.Fatalf("missing file: entries = %v, err = %v", entries, err)
	}
	if calls, listings := requests.Load(), trees.Load(); calls != 1 || listings != 1 {
		t.Errorf("GitLab file lookup made %d requests (%d tree listings), want one tree listing and no probes", calls, listings)
	}
}

func TestGitLabClient_FetchRawFile(t *testing.T) {
	for _, paginated := range []bool{false, true} {
		t.Run(fmt.Sprintf("paginated=%t", paginated), func(t *testing.T) {
			const content = "## 1.0.0\ncontent"
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				switch r.URL.EscapedPath() {
				case "/api/v4/projects/group%2Fsub%2Frepo/repository/tree":
					if r.URL.Query().Get("page") == "1" && paginated {
						w.Header().Set("X-Next-Page", "2")
						fmt.Fprint(w, `[{"name":"CHANGES.md","type":"blob"},{"name":"CHANGELOG.md","type":"tree"}]`)
						return
					}
					fmt.Fprint(w, `[{"name":"CHANGES.md","type":"blob"},{"name":"Changelog.MD","type":"blob"}]`)
				case "/api/v4/projects/group%2Fsub%2Frepo/repository/files/Changelog.MD/raw":
					if r.URL.Query().Get("ref") != "HEAD" {
						t.Error("file read did not target the default branch")
					}
					fmt.Fprint(w, content)
				default:
					t.Errorf("unexpected request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))
			got, name, err := c.FetchRawFile(t.Context(), "group/sub/repo", []string{"CHANGELOG.md", "CHANGES.md"})
			if err != nil || name != "Changelog.MD" || got != content {
				t.Fatalf("got %q, %q, %v; want %q, %q, nil", got, name, err, content, "Changelog.MD")
			}
			want := int32(2)
			if paginated {
				want++
			}
			if n := requests.Load(); n != want {
				t.Errorf("requests = %d, want %d", n, want)
			}
		})
	}
}

// Any package can name a GitLab project holding a huge changelog. A file over
// the cap is refused, not truncated, and the client does not go on to fetch the
// next candidate name.
func TestGitLabClient_FetchRawFile_OversizedFileIsRefused(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/user%2Frepo/repository/tree":
			fmt.Fprint(w, `[{"name":"CHANGELOG.md","type":"blob"},{"name":"CHANGES.md","type":"blob"}]`)
		case "/api/v4/projects/user%2Frepo/repository/files/CHANGELOG.md/raw":
			fmt.Fprint(w, strings.Repeat("x", changelog.MaxFileBytes+1))
		default:
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))
	content, filename, err := c.FetchRawFile(context.Background(), "user/repo", []string{"CHANGELOG.md", "CHANGES.md"})

	if !errors.Is(err, changelog.ErrFileTooLarge) {
		t.Fatalf("err = %v, want ErrFileTooLarge", err)
	}
	if content != "" || filename != "" {
		t.Errorf("got content of %d bytes and filename %q, want none", len(content), filename)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("client made %d requests, want a listing and one file read (no fallback to CHANGES.md)", n)
	}
}

func TestGitLabClient_FetchTags(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.RawPath
		if rawPath == "" {
			rawPath = r.URL.Path
		}
		if rawPath == "/api/v4/projects/user%2Frepo/repository/tags" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[
				{"name":"v1.1.0","commit":{"id":"abc"}},
				{"name":"not-a-version","commit":{"id":"xyz"}},
				{"name":"v1.0.0","commit":{"id":"def"}}
			]`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))
	tags, err := c.FetchTags(context.Background(), "user/repo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tags) != 2 {
		t.Fatalf("expected 2 version tags, got %d", len(tags))
	}
}

func TestGitLabClient_FetchCompare(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.RawPath
		if rawPath == "" {
			rawPath = r.URL.Path
		}
		if rawPath == "/api/v4/projects/user%2Frepo/repository/compare" && r.URL.RawQuery == "from=v1.0.0&to=v1.1.0" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"commits": [
					{"message":"feat: add feature\n\nBody","authored_date":"2024-01-15T00:00:00Z"},
					{"message":"Merge branch 'main'","authored_date":"2024-01-14T00:00:00Z"},
					{"message":"chore: update deps","authored_date":"2024-01-13T00:00:00Z"}
				]
			}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))
	messages, headDate, err := c.FetchCompare(context.Background(), "user/repo", "v1.0.0", "v1.1.0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(messages))
	}
	if messages[0] != "feat: add feature" {
		t.Errorf("message = %q, want \"feat: add feature\"", messages[0])
	}
	if headDate != "2024-01-13T00:00:00Z" {
		t.Errorf("headDate = %q, want \"2024-01-13T00:00:00Z\"", headDate)
	}
}

// TestGitLabClient_BreakerOpensOn5xx verifies that after 5 consecutive 5xx
// responses the breaker trips open and subsequent calls fail fast without
// reaching the server.
func TestGitLabClient_BreakerOpensOn5xx(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))

	for i := 0; i < 5; i++ {
		if _, err := c.FetchTags(t.Context(), "user/repo"); err == nil || errors.Is(err, circuitbreaker.ErrOpen) {
			t.Fatalf("call %d: err = %v, want upstream 500", i, err)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 5 {
		t.Fatalf("expected 5 server hits after 5 failing calls, got %d", got)
	}

	// 6th call should fail fast without hitting the server — breaker is open.
	if _, err := c.FetchTags(context.Background(), "user/repo"); err == nil {
		t.Fatal("expected error once breaker is open, got nil")
	} else if !errors.Is(err, circuitbreaker.ErrOpen) {
		t.Errorf("expected circuitbreaker.ErrOpen, got %v", err)
	}
	if got := atomic.LoadInt32(&hits); got != 5 {
		t.Errorf("expected server hits to stay at 5 once breaker is open, got %d", got)
	}
}

// TestGitLabClient_BreakerNotTrippedBy404 verifies that repeated 404
// responses (repo doesn't exist) do NOT trip the breaker — only transport
// errors and 5xx responses should count as failures.
func TestGitLabClient_BreakerNotTrippedBy404(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))

	for i := 0; i < 10; i++ {
		if _, err := c.FetchTags(context.Background(), "user/repo"); err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 10 {
		t.Errorf("expected all 10 calls to reach the server (breaker should not open on 404s), got %d hits", got)
	}
}

// TestGitLabClient_BreakerOpensOn429 verifies that GitLab throttling counts
// as a failure, like a 5xx does, rather than as a healthy answer.
func TestGitLabClient_BreakerOpensOn429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))
	for i := 0; i < 5; i++ {
		_, _ = c.FetchTags(context.Background(), "user/repo")
	}
	if _, err := c.FetchTags(context.Background(), "user/repo"); !errors.Is(err, circuitbreaker.ErrOpen) {
		t.Errorf("after 5 throttled answers err = %v, want circuitbreaker.ErrOpen", err)
	}
}

// TestGitLabClient_BreakerIgnoresVisitorsWhoLeave verifies that requests the
// caller cancels do not count against GitLab. Source: audit finding
// ext-request-context-shared-work.
func TestGitLabClient_BreakerIgnoresVisitorsWhoLeave(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
			_, _ = w.Write([]byte(`[]`))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	c := gitlab.NewClient(gitlab.WithBaseURL(srv.URL))
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(10*time.Millisecond, cancel)
		if _, err := c.FetchTags(ctx, "user/repo"); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled request %d: err = %v, want context.Canceled", i+1, err)
		}
	}
	if _, err := c.FetchTags(context.Background(), "user/repo"); err != nil {
		t.Errorf("next caller with a healthy GitLab: %v", err)
	}
}

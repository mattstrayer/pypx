package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/pypx/api/internal/changelog"
	"github.com/pypx/api/internal/circuitbreaker"
)

var gitlabURLPattern = regexp.MustCompile(
	`(?i)gitlab\.com/([A-Za-z0-9_.\-/]+?)(?:\.git|/?$)`,
)

var priorityKeys = []string{
	"source",
	"repository",
	"source code",
	"gitlab",
	"homepage",
	"code",
}

// ExtractGitLabRepo extracts the GitLab project path from PyPI project_urls.
// Returns (projectPath, repoURL, ok). projectPath is like "user/repo" or "group/sub/repo".
func ExtractGitLabRepo(projectURLs map[string]string) (projectPath, repoURL string, ok bool) {
	lower := make(map[string]string, len(projectURLs))
	for k, v := range projectURLs {
		lower[strings.ToLower(k)] = v
	}

	var candidates []string
	for _, key := range priorityKeys {
		if v, exists := lower[key]; exists {
			candidates = append(candidates, v)
		}
	}
	// Also scan all values as fallback.
	for _, v := range projectURLs {
		candidates = append(candidates, v)
	}

	for _, rawURL := range candidates {
		if m := gitlabURLPattern.FindStringSubmatch(rawURL); m != nil {
			path := strings.TrimSuffix(m[1], "/")
			// Require at least one slash (namespace/project).
			if !strings.Contains(path, "/") {
				continue
			}
			return path, "https://gitlab.com/" + path, true
		}
	}
	return "", "", false
}

// Release holds a normalized GitLab release.
type Release struct {
	Version     string
	TagName     string
	Title       string
	Body        string
	PublishedAt string
	URL         string
}

// Tag represents a git tag.
type Tag struct {
	Name string
	SHA  string
}

// Client is a minimal GitLab API client.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
	breaker    *circuitbreaker.Breaker
}

type Option func(*Client)

func WithBaseURL(u string) Option {
	return func(c *Client) { c.baseURL = u }
}

func WithToken(tok string) Option {
	return func(c *Client) { c.token = tok }
}

func NewClient(opts ...Option) *Client {
	c := &Client{
		baseURL:    "https://gitlab.com",
		httpClient: &http.Client{Timeout: 15 * time.Second},
		breaker:    circuitbreaker.New(5, 30*time.Second),
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *Client) encodedPath(projectPath string) string {
	return url.PathEscape(projectPath)
}

// get sends one breaker-guarded GET and returns the response for the caller
// to read and close. Any answer below 500, a 404 or 403 included, shows
// GitLab is up and closes the breaker; 5xx and 429 count as failures, and so
// does a transport error unless the caller cancelled it.
func (c *Client) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	}
	var resp *http.Response
	err = c.breaker.Do(ctx, func() (bool, error) {
		var err error
		resp, err = changelog.ConditionalGET(req, c.httpClient.Do)
		if err != nil {
			return errors.Is(err, changelog.ErrNotModified), err
		}
		return circuitbreaker.HealthyStatus(resp.StatusCode), nil
	})
	if errors.Is(err, circuitbreaker.ErrOpen) {
		return nil, fmt.Errorf("gitlab: %w", err)
	}
	if err != nil {
		return nil, err
	}
	return resp, nil
}

var tagVersionRE = regexp.MustCompile(`^v?\d+\.\d[\d.a-zA-Z\-]*$`)

// FetchReleases fetches GitLab releases for the given project path.
func (c *Client) FetchReleases(ctx context.Context, projectPath string) ([]Release, error) {
	path := fmt.Sprintf("/api/v4/projects/%s/releases", c.encodedPath(projectPath))
	return changelog.Revalidate(ctx, c.baseURL+path, func(ctx context.Context) ([]Release, error) {
		return c.fetchReleases(ctx, path, projectPath)
	})
}

func (c *Client) fetchReleases(ctx context.Context, path, projectPath string) ([]Release, error) {
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab releases API returned %d", resp.StatusCode)
	}

	var raw []struct {
		TagName     string `json:"tag_name"`
		Name        string `json:"name"`
		Description string `json:"description"`
		ReleasedAt  string `json:"released_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}

	releases := make([]Release, 0, len(raw))
	for _, r := range raw {
		version := strings.TrimPrefix(r.TagName, "v")
		releases = append(releases, Release{
			Version:     version,
			TagName:     r.TagName,
			Title:       r.Name,
			Body:        r.Description,
			PublishedAt: r.ReleasedAt,
			URL:         fmt.Sprintf("https://gitlab.com/%s/-/releases/%s", projectPath, r.TagName),
		})
	}
	return releases, nil
}

// FetchRawFile lists the root and reads the first candidate that exists,
// matched without regard to case. An oversized file is not replaced by a
// lower-priority candidate.
func (c *Client) FetchRawFile(ctx context.Context, projectPath string, candidates []string) (content, filename string, err error) {
	root := fmt.Sprintf("/api/v4/projects/%s/repository", c.encodedPath(projectPath))
	name, err := c.findChangelog(ctx, root, candidates)
	if err != nil || name == "" {
		return "", "", err
	}
	path := fmt.Sprintf("%s/files/%s/raw?ref=HEAD", root, url.PathEscape(name))
	body, err := changelog.Revalidate(ctx, c.baseURL+path, func(ctx context.Context) (*string, error) {
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("file returned %d", resp.StatusCode)
		}
		text, err := changelog.ReadFile(resp.Body)
		return &text, err
	})
	if err != nil {
		return "", "", fmt.Errorf("gitlab: %s/%s: %w", projectPath, name, err)
	}
	if body == nil {
		return "", "", nil
	}
	return *body, name, nil
}

type treePage struct {
	Entries []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	More bool
}

func (c *Client) findChangelog(ctx context.Context, root string, candidates []string) (string, error) {
	const perPage, maxPages = 100, 10
	var best string
	rank := len(candidates)
	for page := 1; page <= maxPages && rank > 0; page++ {
		path := fmt.Sprintf("%s/tree?per_page=%d&page=%d", root, perPage, page)
		listing, err := changelog.Revalidate(ctx, c.baseURL+path, func(ctx context.Context) (treePage, error) {
			return c.fetchTreePage(ctx, path, perPage)
		})
		if err != nil {
			return "", err
		}
		for i, candidate := range candidates[:rank] {
			for _, entry := range listing.Entries {
				if entry.Type == "blob" && strings.EqualFold(entry.Name, candidate) {
					best, rank = entry.Name, i
					break
				}
			}
			if rank == i {
				break
			}
		}
		if !listing.More || rank == 0 {
			return best, nil
		}
	}
	if len(candidates) == 0 {
		return "", nil
	}
	// A partial listing cannot settle whether a better candidate exists.
	return "", fmt.Errorf("gitlab: repository tree exceeds %d pages", maxPages)
}

func (c *Client) fetchTreePage(ctx context.Context, path string, perPage int) (treePage, error) {
	resp, err := c.get(ctx, path)
	if err != nil {
		return treePage{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return treePage{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return treePage{}, fmt.Errorf("gitlab: repository tree returned %d", resp.StatusCode)
	}
	var page treePage
	if err := json.NewDecoder(resp.Body).Decode(&page.Entries); err != nil {
		return treePage{}, fmt.Errorf("gitlab: decode repository tree: %w", err)
	}
	// GitLab.com may omit pagination headers. Never follow a server-supplied
	// URL with credentials; on a full page also check the next offset locally.
	page.More = resp.Header.Get("X-Next-Page") != "" || strings.Contains(resp.Header.Get("Link"), `rel="next"`) || len(page.Entries) == perPage
	return page, nil
}

// FetchTags returns version-like tags for the project, preserving API order (newest-first).
func (c *Client) FetchTags(ctx context.Context, projectPath string) ([]Tag, error) {
	path := fmt.Sprintf("/api/v4/projects/%s/repository/tags?per_page=50", c.encodedPath(projectPath))
	return changelog.Revalidate(ctx, c.baseURL+path, func(ctx context.Context) ([]Tag, error) {
		return c.fetchTags(ctx, path)
	})
}

func (c *Client) fetchTags(ctx context.Context, path string) ([]Tag, error) {
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab tags API returned %d", resp.StatusCode)
	}

	var raw []struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}

	tags := make([]Tag, 0, len(raw))
	for _, t := range raw {
		if tagVersionRE.MatchString(t.Name) {
			tags = append(tags, Tag{Name: t.Name, SHA: t.Commit.ID})
		}
	}
	return tags, nil
}

var noiseCommitRE = regexp.MustCompile(`(?i)^(merge\b|bump version|version bump|chore[:(]|release[:(]|prepare release|update changelog)`)

// FetchCompare returns filtered commit messages and the date of the HEAD commit
// between base and head refs.
func (c *Client) FetchCompare(ctx context.Context, projectPath, base, head string) (messages []string, headDate string, err error) {
	path := fmt.Sprintf("/api/v4/projects/%s/repository/compare?from=%s&to=%s",
		c.encodedPath(projectPath), url.QueryEscape(base), url.QueryEscape(head))
	cmp, err := changelog.Revalidate(ctx, c.baseURL+path, func(ctx context.Context) (changelog.CompareResult, error) {
		return c.fetchCompare(ctx, path)
	})
	return cmp.Messages, cmp.HeadDate, err
}

func (c *Client) fetchCompare(ctx context.Context, path string) (changelog.CompareResult, error) {
	resp, err := c.get(ctx, path)
	if err != nil {
		return changelog.CompareResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return changelog.CompareResult{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return changelog.CompareResult{}, fmt.Errorf("gitlab compare API returned %d", resp.StatusCode)
	}

	var payload struct {
		Commits []struct {
			Message      string `json:"message"`
			AuthoredDate string `json:"authored_date"`
		} `json:"commits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return changelog.CompareResult{}, err
	}

	const maxCommits = 30
	messages := make([]string, 0, min(maxCommits, len(payload.Commits)))
	for _, cm := range payload.Commits {
		msg := strings.SplitN(cm.Message, "\n", 2)[0]
		if !noiseCommitRE.MatchString(msg) {
			messages = append(messages, msg)
			if len(messages) >= maxCommits {
				break
			}
		}
	}

	cmp := changelog.CompareResult{Messages: messages}
	if n := len(payload.Commits); n > 0 {
		cmp.HeadDate = payload.Commits[n-1].AuthoredDate
	}
	return cmp, nil
}

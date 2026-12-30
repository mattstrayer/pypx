package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pypx/api/internal/changelog"
	"github.com/pypx/api/internal/circuitbreaker"
)

// githubURLPattern matches github.com/{owner}/{repo} with optional trailing
// path segments (e.g. /tree/main), .git suffix, or trailing slash.
var githubURLPattern = regexp.MustCompile(
	`(?i)github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)(?:[/#?]|\.git|$)`,
)

// priorityKeys defines the order in which project_urls keys are checked.
var priorityKeys = []string{
	"source",
	"repository",
	"source code",
	"github",
	"homepage",
	"code",
}

var tagVersionRE = regexp.MustCompile(`^v?\d+\.\d[\d.a-zA-Z\-]*$`)
var noiseCommitRE = regexp.MustCompile(`(?i)^(merge\b|bump version|version bump|chore[:(]|release[:(]|prepare release|update changelog)`)

// ExtractGitHubRepo scans a PyPI project_urls map for a GitHub repository URL.
// Keys are matched case-insensitively in priority order; if none of the
// priority keys match, all values are scanned as a fallback.
// Returns (owner, repo, true) when found, or ("", "", false) otherwise.
func ExtractGitHubRepo(projectURLs map[string]string) (owner, repo string, ok bool) {
	if len(projectURLs) == 0 {
		return "", "", false
	}

	// Build a lowercase-key index for O(1) priority lookups.
	lower := make(map[string]string, len(projectURLs))
	for k, v := range projectURLs {
		lower[strings.ToLower(k)] = v
	}

	// Check priority keys first.
	for _, key := range priorityKeys {
		if v, exists := lower[key]; exists {
			if owner, repo, ok = extractFromURL(v); ok {
				return
			}
		}
	}

	// Fallback: scan all values.
	for _, v := range projectURLs {
		if owner, repo, ok = extractFromURL(v); ok {
			return
		}
	}

	return "", "", false
}

// extractFromURL attempts to parse a GitHub owner/repo from a single URL string.
func extractFromURL(rawURL string) (owner, repo string, ok bool) {
	m := githubURLPattern.FindStringSubmatch(rawURL)
	if m == nil {
		return "", "", false
	}
	owner = m[1]
	repo = strings.TrimSuffix(m[2], ".git")
	return owner, repo, true
}

// ghRelease is the internal JSON representation of a GitHub release.
type ghRelease struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
	HTMLURL     string `json:"html_url"`
}

// Release is the public representation of a GitHub release.
type Release struct {
	Version     string `json:"version"`
	TagName     string `json:"tag_name"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	BodyHTML    string `json:"body_html"`
	PublishedAt string `json:"published_at"`
	URL         string `json:"url"`
}

// RepoOwner holds the GitHub account (user or org) that owns a repository.
type RepoOwner struct {
	Login       string `json:"login"`
	AvatarURL   string `json:"avatar_url"`
	DisplayName string `json:"display_name"` // org/user name, fetched separately
	URL         string `json:"url"`
	IsOrg       bool   `json:"is_org"`
}

// RepoInfo holds health signals for a GitHub repository.
type RepoInfo struct {
	Stars        int       `json:"stars"`
	Forks        int       `json:"forks"`
	OpenIssues   int       `json:"open_issues"`
	LastPushedAt string    `json:"last_pushed_at"`
	Archived     bool      `json:"archived"`
	Owner        RepoOwner `json:"owner"`
}

// Tag represents a git tag with version-like name.
type Tag struct {
	Name string // original tag name (e.g. "v1.2.0")
	SHA  string // commit SHA
}

// ghRepo is the internal JSON shape from GET /repos/{owner}/{repo}.
type ghRepo struct {
	StargazersCount int    `json:"stargazers_count"`
	ForksCount      int    `json:"forks_count"`
	OpenIssuesCount int    `json:"open_issues_count"`
	PushedAt        string `json:"pushed_at"`
	Archived        bool   `json:"archived"`
	Owner           struct {
		Login     string `json:"login"`
		Type      string `json:"type"`
		AvatarURL string `json:"avatar_url"`
	} `json:"owner"`
}

// ghOrgUser is the internal JSON shape from GET /orgs/{login} or /users/{login}.
type ghOrgUser struct {
	Name string `json:"name"`
}

// ErrOwnerNameUnavailable is returned by FetchRepoInfo, beside a usable RepoInfo,
// when the repository answered but its owner's display name could not be read.
// The info's DisplayName is then empty rather than the login, so a caller that
// caches the info knows to ask again instead of keeping a login as the name.
var ErrOwnerNameUnavailable = errors.New("github: owner name unavailable")

// ErrRateLimited is returned when GitHub has refused a request because the rate
// limit is spent, and by every later call until the limit resets. Such a call
// makes no request.
var ErrRateLimited = errors.New("github: rate limited")

const (
	// defaultLimitWait applies when a rate-limit answer names no reset time.
	defaultLimitWait = time.Minute
	// maxLimitWait caps how long one answer can silence the client, so a bad
	// clock or header cannot disable GitHub for good.
	maxLimitWait = time.Hour
)

// Client fetches release data from the GitHub API.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
	breaker    *circuitbreaker.Breaker

	// limitMu guards limitedUntil: while it is in the future, GitHub has said the
	// rate limit is spent. Without the gate every cold page keeps spending
	// requests that are certain to be refused, and each refusal looks like an
	// empty answer.
	limitMu      sync.Mutex
	limitedUntil time.Time
}

// Option is a functional option for configuring a Client.
type Option func(*Client)

// WithBaseURL overrides the default GitHub API base URL (useful for testing).
func WithBaseURL(url string) Option {
	return func(c *Client) {
		c.baseURL = url
	}
}

// WithToken sets a GitHub personal access token for authenticated requests.
func WithToken(token string) Option {
	return func(c *Client) {
		c.token = token
	}
}

// NewClient creates a new GitHub API client with the given options.
func NewClient(opts ...Option) *Client {
	c := &Client{
		baseURL: "https://api.github.com",
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
		breaker: circuitbreaker.New(5, 30*time.Second),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// get issues an authenticated GET. A rate-limit answer closes the gate and is
// returned as ErrRateLimited; any other status is left for the caller to read.
func (c *Client) get(ctx context.Context, rawURL, accept string) (*http.Response, error) {
	if until := c.limitedFor(); until.After(time.Now()) {
		return nil, fmt.Errorf("%w until %s", ErrRateLimited, until.UTC().Format(time.RFC3339))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("github: failed to build request: %w", err)
	}
	req.Header.Set("Accept", accept)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := changelog.ConditionalGET(req, c.httpClient.Do)
	if err != nil {
		return nil, err
	}
	if until, limited := rateLimitReset(resp, time.Now()); limited {
		_ = resp.Body.Close()
		c.limitMu.Lock()
		c.limitedUntil = until
		c.limitMu.Unlock()
		return nil, fmt.Errorf("%w until %s", ErrRateLimited, until.UTC().Format(time.RFC3339))
	}
	return resp, nil
}

func (c *Client) limitedFor() time.Time {
	c.limitMu.Lock()
	defer c.limitMu.Unlock()
	return c.limitedUntil
}

// rateLimitReset reports whether resp is GitHub's rate-limit answer and, if so,
// when to try again. GitHub signals the primary limit with 403 and
// X-RateLimit-Remaining 0, and the secondary limit with 403 or 429 and
// Retry-After. A 403 without either is an ordinary refusal (a blocked or
// private repository).
func rateLimitReset(resp *http.Response, now time.Time) (time.Time, bool) {
	limited := resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden &&
			(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""))
	if !limited {
		return time.Time{}, false
	}

	until := now.Add(defaultLimitWait)
	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
		until = now.Add(time.Duration(secs) * time.Second)
	} else if epoch, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		if reset := time.Unix(epoch, 0); reset.After(now) {
			until = reset
		}
	}
	if latest := now.Add(maxLimitWait); until.After(latest) {
		until = latest
	}
	return until, true
}

// FetchReleases retrieves up to 100 releases for the given owner/repo.
// It returns an empty slice (not an error) on 404 or 403 responses, and
// ErrRateLimited when GitHub's rate limit is spent.
func (c *Client) FetchReleases(ctx context.Context, owner, repo string) ([]Release, error) {
	rawURL := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=100", c.baseURL, owner, repo)
	raw, err := changelog.Revalidate(ctx, rawURL, func(ctx context.Context) ([]ghRelease, error) {
		var raw []ghRelease
		_, err := c.guardedGet(ctx, rawURL, owner, repo, "github: request failed", "github: failed to decode response", &raw)
		return raw, err
	})
	if err != nil {
		return nil, err
	}

	releases := make([]Release, len(raw))
	for i, r := range raw {
		releases[i] = Release{
			Version:     strings.TrimPrefix(r.TagName, "v"),
			TagName:     r.TagName,
			Title:       r.Name,
			Body:        r.Body,
			PublishedAt: r.PublishedAt,
			URL:         r.HTMLURL,
		}
	}
	return releases, nil
}

// guardedGet runs one breaker-guarded JSON GET and decodes the answer into out.
// found is false when GitHub says the repository does not exist or is not
// accessible (404 or 403 that is not a rate limit): that is the upstream
// answering, so it closes the breaker. A rate-limit answer closes it too,
// because GitHub answered; the client's own gate then stops further requests
// until the limit resets. requestMsg and decodeMsg prefix the errors of the
// request and of decoding.
func (c *Client) guardedGet(ctx context.Context, rawURL, owner, repo, requestMsg, decodeMsg string, out any) (found bool, err error) {
	err = c.breaker.Do(ctx, func() (bool, error) {
		resp, err := c.get(ctx, rawURL, acceptJSON)
		if err != nil {
			return errors.Is(err, ErrRateLimited) || errors.Is(err, changelog.ErrNotModified), fmt.Errorf("%s: %w", requestMsg, err)
		}
		defer func() { _ = resp.Body.Close() }()

		switch {
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden:
			return true, nil
		case resp.StatusCode != http.StatusOK:
			return circuitbreaker.HealthyStatus(resp.StatusCode),
				fmt.Errorf("github: unexpected status %d for %s/%s", resp.StatusCode, owner, repo)
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return false, fmt.Errorf("%s: %w", decodeMsg, err)
		}
		found = true
		return true, nil
	})
	if errors.Is(err, circuitbreaker.ErrOpen) {
		return false, fmt.Errorf("github: %w", err)
	}
	return found, err
}

const (
	acceptJSON = "application/vnd.github+json"
	acceptRaw  = "application/vnd.github.raw+json"
)

// FetchRepoInfo retrieves health signals for owner/repo.
// Returns nil (no error) on 404 or 403 — the package simply has no GitHub repo —
// and ErrRateLimited when GitHub's rate limit is spent. When only the owner's
// display name could not be read, it returns the info with an empty DisplayName
// and an error wrapping ErrOwnerNameUnavailable.
func (c *Client) FetchRepoInfo(ctx context.Context, owner, repo string) (*RepoInfo, error) {
	var raw ghRepo
	found, err := c.guardedGet(ctx, fmt.Sprintf("%s/repos/%s/%s", c.baseURL, owner, repo), owner, repo,
		"github: repo request failed", "github: decode repo", &raw)
	if err != nil || !found {
		return nil, err
	}

	isOrg := strings.EqualFold(raw.Owner.Type, "Organization")
	displayName, nameErr := c.fetchOwnerName(ctx, raw.Owner.Login, isOrg)

	ownerURL := "https://github.com/" + raw.Owner.Login
	return &RepoInfo{
		Stars:        raw.StargazersCount,
		Forks:        raw.ForksCount,
		OpenIssues:   raw.OpenIssuesCount,
		LastPushedAt: raw.PushedAt,
		Archived:     raw.Archived,
		Owner: RepoOwner{
			Login:       raw.Owner.Login,
			AvatarURL:   raw.Owner.AvatarURL,
			DisplayName: displayName,
			URL:         ownerURL,
			IsOrg:       isOrg,
		},
	}, nameErr
}

// FetchRawFile returns the content and name of the first candidate filename the
// repository root holds, matched without regard to case ("Changelog.md" matches
// "CHANGELOG.md") and tried in the order given. It lists the root once and then
// fetches the one file, two requests however many names are candidates.
// Returns ("", "", nil) if none exist, changelog.ErrFileTooLarge when the file
// found is over the size cap, and another error when GitHub could not say.
func (c *Client) FetchRawFile(ctx context.Context, owner, repo string, candidates []string) (content, filename string, err error) {
	root := fmt.Sprintf("%s/repos/%s/%s/contents", c.baseURL, owner, repo)
	name, err := changelog.Revalidate(ctx, root, func(ctx context.Context) (string, error) {
		resp, err := c.get(ctx, root, acceptJSON)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
			return "", nil
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("github: contents listing returned %d for %s/%s", resp.StatusCode, owner, repo)
		}
		var listing []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&listing); err != nil {
			return "", fmt.Errorf("github: decode contents listing: %w", err)
		}
		for _, want := range candidates {
			for _, entry := range listing {
				if entry.Type == "file" && strings.EqualFold(entry.Name, want) {
					return entry.Name, nil
				}
			}
		}
		return "", nil
	})
	if err != nil || name == "" {
		return "", "", err
	}

	fileURL := root + "/" + url.PathEscape(name)
	body, err := changelog.Revalidate(ctx, fileURL, func(ctx context.Context) (*string, error) {
		resp, err := c.get(ctx, fileURL, acceptRaw)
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
		return "", "", fmt.Errorf("github: %s/%s/%s: %w", owner, repo, name, err)
	}
	if body == nil {
		return "", "", nil
	}
	return *body, name, nil
}

// FetchTags retrieves up to 50 tags for owner/repo, filtering to version-like tags.
// A repository that does not exist has no tags; any other failure is an error.
func (c *Client) FetchTags(ctx context.Context, owner, repo string) ([]Tag, error) {
	rawURL := fmt.Sprintf("%s/repos/%s/%s/tags?per_page=50", c.baseURL, owner, repo)
	return changelog.Revalidate(ctx, rawURL, func(ctx context.Context) ([]Tag, error) {
		return c.fetchTags(ctx, rawURL, owner, repo)
	})
}

func (c *Client) fetchTags(ctx context.Context, rawURL, owner, repo string) ([]Tag, error) {
	resp, err := c.get(ctx, rawURL, acceptJSON)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: tags returned %d for %s/%s", resp.StatusCode, owner, repo)
	}

	var raw []struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}

	tags := make([]Tag, 0, len(raw))
	for _, t := range raw {
		if tagVersionRE.MatchString(t.Name) {
			tags = append(tags, Tag{Name: t.Name, SHA: t.Commit.SHA})
		}
	}
	return tags, nil
}

// FetchCompare retrieves commit messages between base and head refs, filtering
// noise commits. Returns the messages and the date of the head commit.
func (c *Client) FetchCompare(ctx context.Context, owner, repo, base, head string) (messages []string, headDate string, err error) {
	rawURL := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s", c.baseURL, owner, repo, base, head)
	cmp, err := changelog.Revalidate(ctx, rawURL, func(ctx context.Context) (changelog.CompareResult, error) {
		return c.fetchCompare(ctx, rawURL)
	})
	return cmp.Messages, cmp.HeadDate, err
}

func (c *Client) fetchCompare(ctx context.Context, rawURL string) (changelog.CompareResult, error) {
	resp, err := c.get(ctx, rawURL, acceptJSON)
	if err != nil {
		return changelog.CompareResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return changelog.CompareResult{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return changelog.CompareResult{}, fmt.Errorf("compare API returned %d", resp.StatusCode)
	}

	var payload struct {
		Commits []struct {
			Commit struct {
				Message string `json:"message"`
				Author  struct {
					Date string `json:"date"`
				} `json:"author"`
			} `json:"commit"`
		} `json:"commits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return changelog.CompareResult{}, err
	}

	const maxCommits = 30
	messages := make([]string, 0, min(maxCommits, len(payload.Commits)))
	for _, c := range payload.Commits {
		msg := strings.SplitN(c.Commit.Message, "\n", 2)[0]
		if !noiseCommitRE.MatchString(msg) {
			messages = append(messages, msg)
			if len(messages) >= maxCommits {
				break
			}
		}
	}

	cmp := changelog.CompareResult{Messages: messages}
	if n := len(payload.Commits); n > 0 {
		cmp.HeadDate = payload.Commits[n-1].Commit.Author.Date
	}
	return cmp, nil
}

// fetchOwnerName calls /orgs/{login} or /users/{login} to get the display name.
// An account GitHub answers for without a name, or will not show (404 or a 403
// that is not a rate limit), is named by its login. Any other failure returns
// "" and an error wrapping ErrOwnerNameUnavailable: the name is unknown, not the
// login.
func (c *Client) fetchOwnerName(ctx context.Context, login string, isOrg bool) (string, error) {
	path := "users"
	if isOrg {
		path = "orgs"
	}

	resp, err := c.get(ctx, fmt.Sprintf("%s/%s/%s", c.baseURL, path, login), acceptJSON)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrOwnerNameUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden:
		return login, nil
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("%w: %s/%s returned %d", ErrOwnerNameUnavailable, path, login, resp.StatusCode)
	}

	var ou ghOrgUser
	if err := json.NewDecoder(resp.Body).Decode(&ou); err != nil {
		return "", fmt.Errorf("%w: decode %s/%s: %w", ErrOwnerNameUnavailable, path, login, err)
	}
	if ou.Name == "" {
		return login, nil
	}
	return ou.Name, nil
}

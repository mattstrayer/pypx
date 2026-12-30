package pypi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"regexp"
	"strings"
	"time"

	"github.com/pypx/api/internal/circuitbreaker"
	"github.com/pypx/api/internal/safeurl"
	"github.com/pypx/goopy/wheel"
)

// ErrNotFound is returned by FetchPackage when the package does not exist on PyPI.
var ErrNotFound = errors.New("pypi: package not found")

// validPackageName matches valid PyPI package names: alphanumeric, hyphens,
// underscores, and dots, starting and ending with an alphanumeric character.
var validPackageName = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`)

// MaxNameLength caps a package name. PyPI sets no limit of its own: its
// database only checks the name's characters, and its edge answers 414 once
// the URL passes a few KB. The longest registered names are under 100
// characters, so 255 leaves room for every real project while keeping a
// hostile name out of cache keys and out of the upstream URL.
const MaxNameLength = 255

// ValidateName returns an error if name is not a valid PyPI package name.
// It rejects empty strings, names longer than MaxNameLength, consecutive
// dots (path traversal), and any characters outside the allowed set
// (alphanumeric, hyphen, underscore, dot).
func ValidateName(name string) error {
	if name == "" {
		return fmt.Errorf("pypi: package name must not be empty")
	}
	if len(name) > MaxNameLength {
		return fmt.Errorf("pypi: package name too long")
	}
	// Block consecutive dots before regex to catch "foo..bar" style traversal.
	if strings.Contains(name, "..") {
		return fmt.Errorf("pypi: invalid package name %q", name)
	}
	if !validPackageName.MatchString(name) {
		return fmt.Errorf("pypi: invalid package name %q", name)
	}
	return nil
}

// NormalizeName returns the PEP 503 normalized form of a package name:
// lowercase, with each run of "-", "_" and "." replaced by one "-". PyPI
// answers every spelling of a project with the same data, so cache keys and
// upstream requests use this form to give each project one entry.
func NormalizeName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	sep := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '-' || c == '_' || c == '.' {
			sep = true
			continue
		}
		if sep {
			b.WriteByte('-')
			sep = false
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	if sep {
		b.WriteByte('-')
	}
	return b.String()
}

// validVersion is a permissive allowlist approximating PEP 440 (plus legacy
// versions PyPI still hosts): alphanumerics, dots, underscores, hyphens,
// plus (local versions), bang (epochs), and tilde. It intentionally excludes
// '/', '?', '#', '%', whitespace, and other URL-significant characters so a
// version can never alter the upstream request path or pollute cache keys.
var validVersion = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+!~-]*$`)

// ValidateVersion returns an error if version is not a plausible package
// version string. This is format validation only — it does not check that
// the version exists.
func ValidateVersion(version string) error {
	if version == "" {
		return fmt.Errorf("pypi: version must not be empty")
	}
	if len(version) > 128 {
		return fmt.Errorf("pypi: version too long")
	}
	if !validVersion.MatchString(version) {
		return fmt.Errorf("pypi: invalid version %q", version)
	}
	return nil
}

// PackageInfo holds the metadata from the PyPI "info" field.
type PackageInfo struct {
	Name              string            `json:"name"`
	Version           string            `json:"version"`
	Summary           string            `json:"summary"`
	Description       string            `json:"description"`
	DescriptionType   string            `json:"description_content_type"`
	License           string            `json:"license"`
	LicenseExpression string            `json:"license_expression"`
	Author            string            `json:"author"`
	AuthorEmail       string            `json:"author_email"`
	Maintainer        string            `json:"maintainer"`
	MaintainerEmail   string            `json:"maintainer_email"`
	HomePage          string            `json:"home_page"`
	RequiresPython    string            `json:"requires_python"`
	RequiresDist      []string          `json:"requires_dist"`
	ProjectURLs       map[string]string `json:"project_urls"`
	Classifiers       []string          `json:"classifiers"`
	Keywords          string            `json:"keywords"`
}

// UnmarshalJSON drops the URLs that safeurl refuses. Package authors control
// these values and the web app binds them to href, so every reader of a
// PackageInfo, fresh or from cache, gets only allowed URLs.
func (p *PackageInfo) UnmarshalJSON(data []byte) error {
	type plain PackageInfo
	if err := json.Unmarshal(data, (*plain)(p)); err != nil {
		return err
	}
	if !safeurl.Link(p.HomePage) {
		p.HomePage = ""
	}
	for label, u := range p.ProjectURLs {
		if !safeurl.Link(u) {
			delete(p.ProjectURLs, label)
		}
	}
	return nil
}

// ReleaseFile represents a single distribution file for a release.
type ReleaseFile struct {
	Filename    string `json:"filename"`
	URL         string `json:"url"`
	Size        int64  `json:"size"`
	PackageType string `json:"packagetype"`
	PythonVer   string `json:"python_version"`
	RequiresPy  string `json:"requires_python"`
	UploadTime  string `json:"upload_time_iso_8601"`
	Digests     struct {
		SHA256 string `json:"sha256"`
	} `json:"digests"`
	// Yanked and YankedReason are PEP 592 fields. PyPI sends yanked_reason as
	// null for a file that is not yanked.
	Yanked       bool   `json:"yanked"`
	YankedReason string `json:"yanked_reason"`
}

// YankStatus reports whether a release is yanked and why. PEP 592 yanks files,
// not releases, so a release counts as yanked only when every one of its files
// is; the reason comes from the first yanked file that gives one.
func YankStatus(files []ReleaseFile) (yanked bool, reason string) {
	if len(files) == 0 {
		return false, ""
	}
	for _, f := range files {
		if !f.Yanked {
			return false, ""
		}
		if reason == "" {
			reason = strings.TrimSpace(f.YankedReason)
		}
	}
	return true, reason
}

// ProjectRole is a PyPI account's publishing role, not package-supplied attribution.
type ProjectRole struct {
	Role string `json:"role"`
	User string `json:"user"`
}

// PyPIResponse is the top-level response from the PyPI JSON API.
type PyPIResponse struct {
	Info      PackageInfo              `json:"info"`
	Releases  map[string][]ReleaseFile `json:"releases"`
	URLs      []ReleaseFile            `json:"urls"`
	Ownership struct {
		Roles []ProjectRole `json:"roles"`
	} `json:"ownership"`
}

// Client fetches metadata and project indexes from PyPI.
type Client struct {
	baseURL    string
	httpClient *http.Client
	breaker    *circuitbreaker.Breaker
	// An index outage must not block the JSON fallback.
	simpleBreaker *circuitbreaker.Breaker
}

// Option is a functional option for configuring a Client.
type Option func(*Client)

// WithBaseURL overrides the default PyPI base URL (useful for testing).
func WithBaseURL(url string) Option {
	return func(c *Client) {
		c.baseURL = url
	}
}

// NewClient creates a new PyPI client with the given options.
func NewClient(opts ...Option) *Client {
	c := &Client{
		baseURL: "https://pypi.org",
		httpClient: &http.Client{
			Timeout:   15 * time.Second,
			Transport: wheel.Transport(),
		},
		breaker:       circuitbreaker.New(5, 30*time.Second),
		simpleBreaker: circuitbreaker.New(5, 30*time.Second),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// FetchPackage retrieves the PyPI JSON API response for the named package.
func (c *Client) FetchPackage(ctx context.Context, name string) (*PyPIResponse, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	name = NormalizeName(name)
	desc := fmt.Sprintf("package %q", name)
	return c.fetch(ctx, fmt.Sprintf("%s/pypi/%s/json", c.baseURL, name), desc, ErrNotFound)
}

// FetchPackageAtVersion retrieves the PyPI JSON for a specific version. The
// response shape is identical to FetchPackage, but Info.RequiresDist and other
// metadata are pinned to that version (rather than the latest). Used by the
// diff endpoint to compare requires_dist between releases.
func (c *Client) FetchPackageAtVersion(ctx context.Context, name, version string) (*PyPIResponse, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	if err := ValidateVersion(version); err != nil {
		return nil, err
	}
	name = NormalizeName(name)
	desc := fmt.Sprintf("%q@%s", name, version)
	url := fmt.Sprintf("%s/pypi/%s/%s/json", c.baseURL, name, neturl.PathEscape(version))
	return c.fetch(ctx, url, desc, ErrNotFound)
}

// fetch runs one breaker-guarded request for a PyPI JSON document. desc names
// the target in error text.
//
// A 404 means PyPI is up and has no such project or version, so it closes the
// breaker like a 200 does. Leaving it unrecorded would strand a half-open
// probe that met a mistyped name, and every later request would be refused
// until the process restarted.
func (c *Client) fetch(ctx context.Context, url, desc string, notFound error) (*PyPIResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("pypi: build request: %w", err)
	}

	var result *PyPIResponse
	err = c.breaker.Do(ctx, func() (bool, error) {
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return false, fmt.Errorf("pypi: request failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()

		switch {
		case resp.StatusCode == http.StatusNotFound:
			return true, fmt.Errorf("pypi: %s: %w", desc, notFound)
		case resp.StatusCode != http.StatusOK:
			return circuitbreaker.HealthyStatus(resp.StatusCode),
				fmt.Errorf("pypi: unexpected status %d for %s", resp.StatusCode, desc)
		}

		var decoded PyPIResponse
		if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
			return false, fmt.Errorf("pypi: failed to decode response: %w", err)
		}
		result = &decoded
		return true, nil
	})
	if errors.Is(err, circuitbreaker.ErrOpen) {
		return nil, fmt.Errorf("pypi: %w", err)
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

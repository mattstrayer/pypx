package osv

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	cvss30 "github.com/pandatix/go-cvss/30"
	cvss31 "github.com/pandatix/go-cvss/31"
	cvss40 "github.com/pandatix/go-cvss/40"
	"net/http"
	"sort"
	"strings"
	"time"
)

// VulnInfo is a single vulnerability record from OSV.
type VulnInfo struct {
	ID            string   `json:"id"`
	IDs           []string `json:"ids"`
	Summary       string   `json:"summary"`
	Severity      string   `json:"severity"`
	AffectedRange string   `json:"affected_range"`
	FixedIn       []string `json:"fixed_in,omitempty"`
	URL           string   `json:"url"`
}

// osvQueryRequest is the POST body sent to the OSV API.
type osvQueryRequest struct {
	Version string `json:"version,omitempty"`
	Package struct {
		Name      string `json:"name"`
		Ecosystem string `json:"ecosystem"`
	} `json:"package"`
}

// osvResponse is the top-level JSON response from OSV.
type osvResponse struct {
	Vulns []struct {
		ID               string   `json:"id"`
		Summary          string   `json:"summary"`
		Aliases          []string `json:"aliases"`
		DatabaseSpecific struct {
			Severity string `json:"severity"`
		} `json:"database_specific"`
		Severity []struct {
			Type  string `json:"type"`
			Score string `json:"score"`
		} `json:"severity"`
		Affected []struct {
			Package struct {
				Name      string `json:"name"`
				Ecosystem string `json:"ecosystem"`
			} `json:"package"`
			Ranges []struct {
				Type   string `json:"type"`
				Events []struct {
					Introduced   string `json:"introduced,omitempty"`
					Fixed        string `json:"fixed,omitempty"`
					LastAffected string `json:"last_affected,omitempty"`
				} `json:"events"`
			} `json:"ranges"`
		} `json:"affected"`
		References []struct {
			URL string `json:"url"`
		} `json:"references"`
	} `json:"vulns"`
}

// Client queries the OSV.dev vulnerability database.
type Client struct {
	baseURL    string
	httpClient *http.Client
}

// Option configures a Client.
type Option func(*Client)

// WithBaseURL overrides the OSV API base URL (for testing).
func WithBaseURL(url string) Option {
	return func(c *Client) { c.baseURL = url }
}

// NewClient creates a new OSV client.
func NewClient(opts ...Option) *Client {
	c := &Client{
		baseURL:    "https://api.osv.dev",
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// FetchVulns returns vulnerabilities for the named PyPI package. When version
// is non-empty only vulnerabilities affecting that specific version are returned;
// otherwise all historical vulnerabilities are returned.
func (c *Client) FetchVulns(ctx context.Context, name, version string) ([]VulnInfo, error) {
	var body osvQueryRequest
	body.Version = version
	body.Package.Name = name
	body.Package.Ecosystem = "PyPI"

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("osv: encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/query", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("osv: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("osv: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("osv: unexpected status %d", resp.StatusCode)
	}

	var result osvResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("osv: decode response: %w", err)
	}

	// Alias sets can overlap transitively, so group records before combining fields.
	parent := make([]int, len(result.Vulns))
	for i := range parent {
		parent[i] = i
	}
	var root func(int) int
	root = func(i int) int {
		if parent[i] != i {
			parent[i] = root(parent[i])
		}
		return parent[i]
	}
	seen := map[string]int{}
	for i, v := range result.Vulns {
		for _, id := range append([]string{v.ID}, v.Aliases...) {
			if id == "" {
				continue
			}
			if j, ok := seen[id]; ok {
				parent[root(i)] = root(j)
			} else {
				seen[id] = i
			}
		}
	}
	groups := map[int]*VulnInfo{}
	order := []int{}
	for i, v := range result.Vulns {
		key := root(i)
		vi := groups[key]
		if vi == nil {
			vi = &VulnInfo{Severity: "Unknown"}
			groups[key] = vi
			order = append(order, key)
		}
		for _, id := range append([]string{v.ID}, v.Aliases...) {
			vi.IDs = appendUnique(vi.IDs, id)
		}
		if vi.ID == "" || (strings.HasPrefix(v.ID, "GHSA-") && !strings.HasPrefix(vi.ID, "GHSA-")) {
			vi.ID = v.ID
			vi.URL = ""
			if len(v.References) > 0 {
				vi.URL = v.References[0].URL
			}
		}
		if vi.Summary == "" {
			vi.Summary = v.Summary
		}
		// Records of one issue disagree on severity; the highest is shown.
		severity := severityFor(v.DatabaseSpecific.Severity, v.Severity)
		if severityRank(severity) > severityRank(vi.Severity) {
			vi.Severity = severity
		}
		for _, a := range v.Affected {
			if a.Package.Ecosystem != "PyPI" || normalize(a.Package.Name) != normalize(name) {
				continue
			}
			for _, r := range a.Ranges {
				if r.Type != "ECOSYSTEM" {
					continue
				}
				// Events alternate: introduced opens a span, fixed or last_affected
				// closes it. A range can hold several spans, so each closed pair is
				// kept; an unclosed one runs to the latest release.
				introduced := ""
				active := false
				for _, e := range r.Events {
					if e.Introduced != "" {
						introduced = e.Introduced
						active = true
					}
					end, op := e.Fixed, "<"
					if end == "" && e.LastAffected != "" {
						end, op = e.LastAffected, "<="
					}
					if end != "" && active {
						span := interval(introduced, op, end)
						vi.AffectedRange = addSpan(vi.AffectedRange, span)
						active = false
					}
					if e.Fixed != "" {
						vi.FixedIn = appendUnique(vi.FixedIn, e.Fixed)
					}
				}
				if active {
					vi.AffectedRange = addSpan(vi.AffectedRange, interval(introduced, "", ""))
				}
			}
		}
	}
	vulns := make([]VulnInfo, 0, len(order))
	for _, key := range order {
		vi := groups[key]
		sort.Strings(vi.IDs)
		if vi.URL == "" {
			vi.URL = "https://osv.dev/vulnerability/" + vi.ID
		}
		vulns = append(vulns, *vi)
	}
	return vulns, nil
}

func appendUnique(values []string, value string) []string {
	if value == "" {
		return values
	}
	for _, v := range values {
		if v == value {
			return values
		}
	}
	return append(values, value)
}

func normalize(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r == '-' || r == '_' || r == '.' }), "-")
}

// interval renders one affected span. OSV writes "0" for "from the first
// release", which carries no lower bound; op is "<" for a fixed version and
// "<=" for last_affected, which is inclusive.
func interval(start, op, end string) string {
	s := ""
	if start != "0" {
		s = ">=" + start
	}
	if end != "" {
		if s != "" {
			s += ", "
		}
		s += op + end
	}
	if s == "" {
		return "all versions"
	}
	return s
}

func addSpan(existing, span string) string {
	for _, old := range strings.Split(existing, " || ") {
		if old == span {
			return existing
		}
	}
	if existing == "" {
		return span
	}
	return existing + " || " + span
}

func severityRank(s string) int {
	switch strings.ToUpper(s) {
	case "CRITICAL":
		return 4
	case "HIGH":
		return 3
	case "MODERATE", "MEDIUM":
		return 2
	case "LOW":
		return 1
	}
	return 0
}

// severityFor prefers the label the database publishes (GitHub says MODERATE
// where CVSS says MEDIUM) and otherwise derives one from the CVSS base score.
// CVSS 4.0 vectors need their own scorer: they name impacts VC/VI/VA, not C/I/A.
func severityFor(database string, entries []struct {
	Type  string `json:"type"`
	Score string `json:"score"`
}) string {
	if severityRank(database) > 0 {
		if strings.EqualFold(database, "MODERATE") {
			return "MEDIUM"
		}
		return strings.ToUpper(database)
	}
	for _, e := range entries {
		score := -1.0
		switch {
		case strings.HasPrefix(e.Score, "CVSS:4.0/"):
			if v, err := cvss40.ParseVector(e.Score); err == nil {
				score = v.Score()
			}
		case strings.HasPrefix(e.Score, "CVSS:3.1/"):
			if v, err := cvss31.ParseVector(e.Score); err == nil {
				score = v.BaseScore()
			}
		case strings.HasPrefix(e.Score, "CVSS:3.0/"):
			if v, err := cvss30.ParseVector(e.Score); err == nil {
				score = v.BaseScore()
			}
		}
		switch {
		case score >= 9:
			return "CRITICAL"
		case score >= 7:
			return "HIGH"
		case score >= 4:
			return "MEDIUM"
		case score > 0:
			return "LOW"
		case score == 0:
			return "NONE"
		}
	}
	return "Unknown"
}

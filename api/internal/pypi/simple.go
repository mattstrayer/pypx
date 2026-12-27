package pypi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// PEP 792 project statuses.
const (
	StatusActive      = "active"
	StatusArchived    = "archived"
	StatusDeprecated  = "deprecated"
	StatusQuarantined = "quarantined"
)

// ProjectStatus is a project's PEP 792 status as the Simple API reports it.
// The JSON API at /pypi/{name}/json carries no status, and it answers 404 for
// a quarantined project that the Simple API still lists.
type ProjectStatus struct {
	Status string `json:"status"`
}

// simpleJSONAccept selects the PEP 691 JSON form of the Simple API.
const simpleJSONAccept = "application/vnd.pypi.simple.v1+json"

// maxSimpleBytes caps what FetchProjectStatus reads. A project index lists
// every file, so the largest ones run to a few megabytes; this leaves room
// without letting a hostile response grow without bound.
const maxSimpleBytes = 32 << 20

var nonNameRun = regexp.MustCompile(`[-_.]+`)

// FetchProjectStatus returns the PEP 792 status from /simple/{name}/.
// A project whose index carries no project-status is active, per the PEP.
// A project the Simple API does not list returns ErrNotFound.
func (c *Client) FetchProjectStatus(ctx context.Context, name string) (*ProjectStatus, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	if err := c.breaker.Allow(); err != nil {
		return nil, fmt.Errorf("pypi: %w", err)
	}

	// The index is served at the PEP 503 normalized name; other spellings
	// redirect, and asking for the final path directly saves that hop.
	normalized := nonNameRun.ReplaceAllString(strings.ToLower(name), "-")
	url := fmt.Sprintf("%s/simple/%s/", c.baseURL, normalized)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("pypi: build request: %w", err)
	}
	req.Header.Set("Accept", simpleJSONAccept)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.breaker.RecordFailure()
		return nil, fmt.Errorf("pypi: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("pypi: simple index for %q: %w", name, ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		c.breaker.RecordFailure()
		return nil, fmt.Errorf("pypi: unexpected status %d for simple index of %q", resp.StatusCode, name)
	}

	var index struct {
		ProjectStatus *ProjectStatus `json:"project-status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxSimpleBytes)).Decode(&index); err != nil {
		c.breaker.RecordFailure()
		return nil, fmt.Errorf("pypi: failed to decode simple index: %w", err)
	}

	c.breaker.RecordSuccess()
	if index.ProjectStatus == nil || index.ProjectStatus.Status == "" {
		return &ProjectStatus{Status: StatusActive}, nil
	}
	return index.ProjectStatus, nil
}

package pypi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
	Reason string `json:"reason,omitempty"`
}

// SimpleIndex is the part of the PyPI project index used for package notices and file links.
type SimpleIndex struct {
	ProjectStatus *ProjectStatus `json:"project-status"`
	Files         []SimpleFile   `json:"files"`
}

type SimpleFile struct {
	Filename         string          `json:"filename"`
	URL              string          `json:"url"`
	CoreMetadata     json.RawMessage `json:"core-metadata,omitempty"`
	DistInfoMetadata json.RawMessage `json:"dist-info-metadata,omitempty"`
	Provenance       string          `json:"provenance,omitempty"`
}

// simpleJSONAccept selects the PEP 691 JSON form of the Simple API.
const simpleJSONAccept = "application/vnd.pypi.simple.v1+json"

// A project index lists every file; bound the size of a single response.
const maxSimpleBytes = 32 << 20

// FetchProjectStatus returns the PEP 792 status from /simple/{name}/.
func (c *Client) FetchProjectStatus(ctx context.Context, name string) (*ProjectStatus, error) {
	index, err := c.FetchSimple(ctx, name)
	if err != nil {
		return nil, err
	}
	return index.Status(), nil
}

// Status defaults to active when the index has no marker, as specified by PEP 792.
func (i SimpleIndex) Status() *ProjectStatus {
	if i.ProjectStatus == nil || i.ProjectStatus.Status == "" {
		return &ProjectStatus{Status: StatusActive}
	}
	return i.ProjectStatus
}

// FetchSimple reads /simple/{name}/ in its JSON form. An unlisted project returns ErrNotFound.
func (c *Client) FetchSimple(ctx context.Context, name string) (*SimpleIndex, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	if err := c.breaker.Allow(); err != nil {
		return nil, fmt.Errorf("pypi: %w", err)
	}

	// The index is served at the PEP 503 normalized name; other spellings
	// redirect, and asking for the final path directly saves that hop.
	url := fmt.Sprintf("%s/simple/%s/", c.baseURL, NormalizeName(name))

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

	var index SimpleIndex
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxSimpleBytes)).Decode(&index); err != nil {
		c.breaker.RecordFailure()
		return nil, fmt.Errorf("pypi: failed to decode simple index: %w", err)
	}

	c.breaker.RecordSuccess()
	return &index, nil
}

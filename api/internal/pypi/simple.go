package pypi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/pypx/api/internal/circuitbreaker"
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

// SimpleIndex is the PEP 691 JSON project index: its PEP 792 status for package
// notices, and the PEP 700 versions and files for file links and release history.
type SimpleIndex struct {
	ProjectStatus *ProjectStatus `json:"project-status"`
	Versions      []string       `json:"versions"`
	Files         []SimpleFile   `json:"files"`
}

type SimpleFile struct {
	Filename         string            `json:"filename"`
	URL              string            `json:"url"`
	Size             *int64            `json:"size"`
	UploadTime       string            `json:"upload-time"`
	RequiresPy       string            `json:"requires-python"`
	Hashes           map[string]string `json:"hashes"`
	Yanked           SimpleYank        `json:"yanked"`
	CoreMetadata     json.RawMessage   `json:"core-metadata,omitempty"`
	DistInfoMetadata json.RawMessage   `json:"dist-info-metadata,omitempty"`
	Provenance       string            `json:"provenance,omitempty"`
}

// PEP 592 uses a boolean or a reason string, including an empty string for
// a yanked file with no reason.
type SimpleYank struct {
	Yanked bool
	Reason string
}

func (y *SimpleYank) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		*y = SimpleYank{Yanked: true}
	case "false":
		*y = SimpleYank{}
	default:
		if len(data) == 0 || data[0] != '"' {
			return fmt.Errorf("pypi: yanked must be a boolean or string")
		}
		var reason string
		if err := json.Unmarshal(data, &reason); err != nil {
			return err
		}
		*y = SimpleYank{Yanked: true, Reason: reason}
	}
	return nil
}

// MarshalJSON writes the PEP 592 form back, so an index stored in the cache
// decodes to the same yank.
func (y SimpleYank) MarshalJSON() ([]byte, error) {
	switch {
	case !y.Yanked:
		return []byte("false"), nil
	case y.Reason == "":
		return []byte("true"), nil
	default:
		return json.Marshal(y.Reason)
	}
}

// simpleJSONAccept selects the PEP 691 JSON form of the Simple API.
const simpleJSONAccept = "application/vnd.pypi.simple.v1+json"

// A project index lists every file; cap the decompressed response, not just
// what fits in a decoder buffer.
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

// FetchSimple reads /simple/{name}/ in its JSON form. An unlisted project returns
// ErrNotFound. It has its own breaker: an index outage must not block the JSON API.
func (c *Client) FetchSimple(ctx context.Context, name string) (*SimpleIndex, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	// The index is served at the PEP 503 normalized name; other spellings
	// redirect, and asking for the final path directly saves that hop.
	name = NormalizeName(name)
	url := fmt.Sprintf("%s/simple/%s/", c.baseURL, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("pypi: build request: %w", err)
	}
	req.Header.Set("Accept", simpleJSONAccept)
	var index SimpleIndex
	err = c.simpleBreaker.Do(ctx, func() (bool, error) {
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return false, fmt.Errorf("pypi: request for simple index of %q: %w", name, err)
		}
		defer func() { _ = resp.Body.Close() }()
		switch resp.StatusCode {
		case http.StatusNotFound:
			return true, fmt.Errorf("pypi: simple index for %q: %w", name, ErrNotFound)
		case http.StatusOK:
		default:
			return circuitbreaker.HealthyStatus(resp.StatusCode), fmt.Errorf("pypi: unexpected status %d for simple index of %q", resp.StatusCode, name)
		}

		body := &io.LimitedReader{R: resp.Body, N: maxSimpleBytes + 1}
		dec := json.NewDecoder(body)
		if err := dec.Decode(&index); err != nil {
			return false, fmt.Errorf("pypi: decode simple index for %q: %w", name, err)
		}
		// The second decode consumes trailing whitespace, so a complete JSON
		// object followed by an oversized body is not accepted either.
		trailing := dec.Decode(new(json.RawMessage))
		if body.N == 0 {
			return false, fmt.Errorf("pypi: simple index for %q exceeds %d bytes", name, maxSimpleBytes)
		}
		if trailing != io.EOF {
			return false, fmt.Errorf("pypi: invalid data after simple index for %q", name)
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return &index, nil
}

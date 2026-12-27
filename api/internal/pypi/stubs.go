package pypi

import (
	"context"
	"fmt"
	"net/http"
)

// TypeSupport describes whether a package ships type information.
type TypeSupport struct {
	// Status is one of "typed", "stubs", or "untyped".
	// "typed"   — the package's wheel ships a py.typed marker (PEP 561).
	//             Detected by CheckPyTyped (typed.go); the handler package's
	//             withPyTyped runs it after CheckTypeSupport, for extras and
	//             compare alike, and lets a py.typed hit override "stubs".
	// "stubs"   — a separate types-{name} or {name}-stubs package exists.
	// "untyped" — no type information found.
	// StubsPackage names the stub package when one exists; it may remain
	// set alongside Status "typed" when a package ships py.typed AND a
	// known stubs package exists.
	Status       string `json:"status"`
	StubsPackage string `json:"stubs_package,omitempty"`
}

// CheckTypeSupport checks PyPI for stub packages for the given package name.
// It checks for types-{name} first, then {name}-stubs.
// Returns TypeSupport with Status "stubs" if found, "untyped" otherwise.
// It never returns "typed" — the handler package upgrades Status to "typed"
// separately via CheckPyTyped when the wheel ships a py.typed marker.
//
// The error is non-nil when "untyped" is only a guess because a lookup failed
// and no stub package turned up; the caller should not remember that answer.
func CheckTypeSupport(ctx context.Context, c *Client, name string) (TypeSupport, error) {
	candidates := []string{
		"types-" + name,
		name + "-stubs",
	}
	var lookupErr error
	for _, candidate := range candidates {
		exists, err := packageExists(ctx, c, candidate)
		if exists {
			return TypeSupport{Status: "stubs", StubsPackage: candidate}, nil
		}
		if err != nil {
			lookupErr = err
		}
	}
	return TypeSupport{Status: "untyped"}, lookupErr
}

// packageExists reports whether the named package exists on PyPI. The error is
// non-nil when PyPI could not say.
func packageExists(ctx context.Context, c *Client, name string) (bool, error) {
	url := fmt.Sprintf("%s/pypi/%s/json", c.baseURL, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	_ = resp.Body.Close()
	if transientStatus(resp.StatusCode) {
		return false, fmt.Errorf("pypi: HEAD %s returned %d", name, resp.StatusCode)
	}
	return resp.StatusCode == http.StatusOK, nil
}

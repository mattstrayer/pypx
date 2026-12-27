package handler

import (
	"context"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
)

// withPyTyped upgrades ts to "typed" when the release's wheel ships a py.typed
// marker (PEP 561). A shipped marker outranks a stubs package, which outranks
// nothing, so extras and compare agree on the order typed, stubs, untyped.
//
// The verdict is cached per version because a release's files never change.
// partial is true when the wheel could not be read: the answer is then not
// cached, and the caller should not remember its own answer for long either.
func withPyTyped(ctx context.Context, client *pypi.Client, c cache.Cacher, name string, resp *pypi.PyPIResponse, ts pypi.TypeSupport) (out pypi.TypeSupport, partial bool) {
	if ts.Status == "typed" || resp == nil {
		return ts, false
	}
	key := "typed:" + pypi.NormalizeName(name) + ":" + resp.Info.Version
	if data, _, err := c.Get(key, 0); err == nil && data != nil {
		if string(data) == "1" {
			ts.Status = "typed"
		}
		return ts, false
	}
	wheelURL := pypi.ExtractWheelURL(resp.URLs)
	if wheelURL == "" {
		// No wheel to read: untyped for this version, which never changes.
		c.Set(key, []byte("0"), 0) //nolint:errcheck
		return ts, false
	}
	typed, err := pypi.CheckPyTyped(ctx, client, wheelURL)
	switch {
	case err != nil:
		// "No py.typed" is not known, so asking again later is cheaper than
		// remembering a guess for good.
		return ts, true
	case typed:
		ts.Status = "typed"
		c.Set(key, []byte("1"), 0) //nolint:errcheck
	default:
		c.Set(key, []byte("0"), 0) //nolint:errcheck
	}
	return ts, false
}

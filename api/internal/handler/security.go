package handler

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/textfmt"
)

const securityTTL = 24 * time.Hour

// SecurityResponse is the response for GET /api/packages/{name}/security.
type SecurityResponse struct {
	Package   string         `json:"package"`
	Version   string         `json:"version"`
	Vulns     []osv.VulnInfo `json:"vulns"`
	CheckedAt string         `json:"checked_at"`
}

// SecurityHandler serves vulnerability data from OSV.dev.
type SecurityHandler struct {
	pkg   *PackageHandler
	osv   *osv.Client
	cache cache.Cacher
}

// NewSecurityHandler creates a new SecurityHandler. pkg confirms that a
// package and version exist before a request spends an OSV call and a
// permanent cache row on them.
func NewSecurityHandler(osvClient *osv.Client, c cache.Cacher, pkg *PackageHandler) *SecurityHandler {
	return &SecurityHandler{osv: osvClient, cache: c, pkg: pkg}
}

// fetchSecurity returns security data for a package. A stale answer is returned
// at once and refreshed in the background; a miss is fetched once however many
// visitors ask for it. It returns the decoded SecurityResponse, the encoded JSON,
// and whether the answer is fresh.
func (h *SecurityHandler) fetchSecurity(ctx context.Context, name, version string) (SecurityResponse, []byte, bool, error) {
	// v2: entries cached before records were merged by alias list one advisory
	// per record id and keep fixed_in as a string.
	cacheKey := "security:v2:" + pypi.NormalizeName(name)
	if version != "" {
		cacheKey += ":" + version
	}

	resp, entry, err := cache.LoadJSON(ctx, h.cache, cacheKey, securityTTL, func(ctx context.Context) (SecurityResponse, bool, error) {
		vulns, err := h.osv.FetchVulns(ctx, name, version)
		if err != nil {
			return SecurityResponse{}, false, err
		}
		if vulns == nil {
			vulns = []osv.VulnInfo{}
		}
		return SecurityResponse{
			Package:   name,
			Version:   version,
			Vulns:     vulns,
			CheckedAt: time.Now().UTC().Format(time.RFC3339),
		}, false, nil
	})
	if err != nil {
		return SecurityResponse{}, nil, false, err
	}
	return resp, entry.Data, entry.Fresh, nil
}

// securityCacheControl lets a client keep a fresh answer for the full TTL and a
// stale one for a minute, so the browser asks again once the refresh has landed.
func securityCacheControl(fresh bool) string {
	if fresh {
		return "public, max-age=86400"
	}
	return "public, max-age=60"
}

// resolveVersion returns the version to check: the ?version= asked for, or the
// latest release when it is absent or empty. A package PyPI does not know
// answers 404 here, since OSV answers an empty list for any name and that would
// read as "no known vulnerabilities". A version the package never released
// answers 400, so the cache holds one row per real version and nothing else. A
// package whose release list is empty skips that check, since there is nothing
// to compare against.
func (h *SecurityHandler) resolveVersion(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	pkg, err := h.pkg.FetchPackage(r.Context(), name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
		} else {
			http.Error(w, "failed to fetch package", http.StatusBadGateway)
		}
		return "", false
	}
	version := r.URL.Query().Get("version")
	if version == "" {
		return pkg.Info.Version, true
	}
	pkg, _ = h.pkg.withReleases(r.Context(), name, pkg)
	if _, released := pkg.Releases[version]; !released && len(pkg.Releases) > 0 {
		http.Error(w, "version does not exist: "+version, http.StatusBadRequest)
		return "", false
	}
	return version, true
}

// lookup validates the request, then returns the security data for the
// package and version it names, and whether that answer is fresh. It writes
// the error response itself and returns ok false when it fails.
func (h *SecurityHandler) lookup(w http.ResponseWriter, r *http.Request) (resp SecurityResponse, encoded []byte, fresh, ok bool) {
	name, ok := packageName(w, r)
	if !ok {
		return resp, nil, false, false
	}
	if version := r.URL.Query().Get("version"); version != "" {
		if err := pypi.ValidateVersion(version); err != nil {
			http.Error(w, "invalid version", http.StatusBadRequest)
			return resp, nil, false, false
		}
	}
	version, ok := h.resolveVersion(w, r, name)
	if !ok {
		return resp, nil, false, false
	}
	resp, encoded, fresh, err := h.fetchSecurity(r.Context(), name, version)
	if err != nil {
		http.Error(w, "failed to fetch security data", http.StatusBadGateway)
		return resp, nil, false, false
	}
	return resp, encoded, fresh, true
}

// Get handles GET /api/packages/{name}/security.
// Accepts an optional ?version= query param; when provided only advisories
// affecting that specific version are returned. An empty version means the
// latest release, so the answer matches the version the package page shows.
// A package PyPI does not know answers 404.
func (h *SecurityHandler) Get(w http.ResponseWriter, r *http.Request) {
	_, encoded, fresh, ok := h.lookup(w, r)
	if !ok {
		return
	}

	w.Header().Set("Cache-Control", securityCacheControl(fresh))
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

// GetText handles GET /api/packages/{name}/security.txt.
func (h *SecurityHandler) GetText(w http.ResponseWriter, r *http.Request) {
	resp, _, fresh, ok := h.lookup(w, r)
	if !ok {
		return
	}

	body := textfmt.FormatSecurity(&textfmt.SecurityInput{
		Package:   resp.Package,
		Version:   resp.Version,
		CheckedAt: resp.CheckedAt,
		Vulns:     resp.Vulns,
	})

	w.Header().Set("Cache-Control", securityCacheControl(fresh))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

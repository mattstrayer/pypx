package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/safego"
	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/textfmt"
)

// jsonEncode writes v as JSON to w, returning any encoding error.
func jsonEncode(w http.ResponseWriter, v any) error {
	return json.NewEncoder(w).Encode(v)
}

const compareMaxPackages = 5

// CompareHandler serves the cross-package compare endpoint. It composes data
// from existing services rather than fetching anything new.
type CompareHandler struct {
	pkg    *PackageHandler
	pypi   *pypi.Client
	osv    *osv.Client
	search *search.Index
}

// NewCompareHandler creates a CompareHandler with the dependencies it needs.
func NewCompareHandler(pkg *PackageHandler, pypiClient *pypi.Client, osvClient *osv.Client, idx *search.Index) *CompareHandler {
	return &CompareHandler{pkg: pkg, pypi: pypiClient, osv: osvClient, search: idx}
}

// parseNames validates and deduplicates a comma-separated pkgs query parameter.
// Returns (names, errMsg) where errMsg is non-empty on validation failure.
func parseNames(raw string) ([]string, string) {
	if raw == "" {
		return nil, "query parameter 'pkgs' is required"
	}
	parts := strings.Split(raw, ",")
	names := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		n := strings.TrimSpace(p)
		if n == "" {
			continue
		}
		if err := pypi.ValidateName(n); err != nil {
			return nil, "invalid package name: " + n
		}
		n = pypi.NormalizeName(n)
		if seen[n] {
			continue
		}
		seen[n] = true
		names = append(names, n)
	}
	if len(names) == 0 {
		return nil, "no valid package names provided"
	}
	if len(names) > compareMaxPackages {
		return nil, "too many packages, max 5"
	}
	return names, ""
}

// build assembles a CompareInput for the given package names. It fans out
// per-package fetches in parallel and preserves input order.
func (h *CompareHandler) build(ctx context.Context, names []string) (*textfmt.CompareInput, bool) {
	type slot struct {
		input   *textfmt.ComparePackageInput
		skipped *textfmt.SkippedPackage
		stale   bool
	}
	results := make([]slot, len(names))
	// Every slot starts as a failure, so a package whose goroutine panicked is
	// reported as skipped instead of silently missing from the comparison.
	for i, name := range names {
		results[i] = slot{skipped: &textfmt.SkippedPackage{Name: name, Reason: "fetch error"}}
	}
	var wg sync.WaitGroup
	wg.Add(len(names))
	for i, name := range names {
		safego.Go("compare.fetchOne", func() {
			defer wg.Done()
			results[i] = h.fetchOne(ctx, name)
		})
	}
	wg.Wait()

	in := &textfmt.CompareInput{}
	fresh := true
	for _, res := range results {
		fresh = fresh && !res.stale
		if res.skipped != nil {
			in.Skipped = append(in.Skipped, *res.skipped)
		}
		if res.input != nil {
			in.Packages = append(in.Packages, *res.input)
		}
	}
	return in, fresh
}

// Get handles GET /api/compare.txt?pkgs=a,b,c.
func (h *CompareHandler) Get(w http.ResponseWriter, r *http.Request) {
	names, errMsg := parseNames(strings.TrimSpace(r.URL.Query().Get("pkgs")))
	if errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}

	in, fresh := h.build(r.Context(), names)

	w.Header().Set("Cache-Control", packageCacheControl(fresh))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(textfmt.FormatCompare(in))) //nolint:errcheck
}

// GetJSON handles GET /api/compare?pkgs=a,b,c — same assembly as Get but
// returns the CompareInput struct as JSON.
func (h *CompareHandler) GetJSON(w http.ResponseWriter, r *http.Request) {
	names, errMsg := parseNames(strings.TrimSpace(r.URL.Query().Get("pkgs")))
	if errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}

	in, fresh := h.build(r.Context(), names)

	w.Header().Set("Cache-Control", packageCacheControl(fresh))
	w.Header().Set("Content-Type", "application/json")
	if err := jsonEncode(w, compareResponse(in)); err != nil {
		// Header already sent; nothing useful to do here.
		_ = err
	}
}

// fetchOne assembles one package's compare row. Returns either an input
// (success) or a SkippedPackage (failure). Best-effort secondary signals
// (vulns, downloads, typed) are not allowed to skip the whole package.
func (h *CompareHandler) fetchOne(ctx context.Context, name string) (out struct {
	input   *textfmt.ComparePackageInput
	skipped *textfmt.SkippedPackage
	stale   bool
}) {
	data, err := h.pkg.loadPackageData(ctx, name)
	if err != nil {
		switch {
		case errors.Is(err, pypi.ErrNotFound):
			s := textfmt.SkippedPackage{Name: name, Reason: "not found"}
			out.skipped = &s
		default:
			s := textfmt.SkippedPackage{Name: name, Reason: "fetch error"}
			out.skipped = &s
		}
		return
	}

	out.stale = !data.Fresh()
	pkg := buildPackageMetadata(data.Resp)
	row := textfmt.ComparePackageInput{
		Name:             pkg.Name,
		Version:          pkg.Version,
		Summary:          pkg.Summary,
		License:          pkg.License,
		PythonMin:        pkg.PythonVersions.MinVersion,
		InstallSize:      pkg.InstallSize,
		ModuleFormat:     pkg.ModuleFormat,
		LastReleasedDate: dateOnly(pkg.ReleaseCadence.LastReleasedAt),
		ReleasesLast12Mo: pkg.ReleaseCadence.ReleasesLast12Mo,
		DepCount:         pkg.Dependencies.RequiredCount(),
		RepoURL:          extractRepoURL(pkg.ProjectURLs),
		DocURL:           pkg.DocURL,
	}

	// Best-effort secondary signals — run in parallel with a short shared timeout.
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var sg sync.WaitGroup
	sg.Add(3)
	safego.Go("compare.vulns", func() {
		defer sg.Done()
		if vulns, verr := h.osv.FetchVulns(ctx2, name, pkg.Version); verr == nil {
			count := len(vulns)
			row.VulnCount = &count
		}
	})
	safego.Go("compare.downloads", func() {
		defer sg.Done()
		if entry, ok, lerr := h.search.Lookup(ctx2, name); lerr == nil && ok {
			row.Downloads30d = entry.Downloads
		}
	})
	safego.Go("compare.typed", func() {
		defer sg.Done()
		ts, _ := pypi.CheckTypeSupport(ctx2, h.pypi, name) // compare shows a best-effort column and caches nothing
		ts, _ = withPyTyped(ctx2, h.pypi, h.pkg.cache, name, data.Resp, ts)
		switch ts.Status {
		case "typed":
			row.Typed = "yes"
		case "stubs":
			row.Typed = "stubs"
		default:
			row.Typed = "no"
		}
	})
	sg.Wait()

	out.input = &row
	return
}

// dateOnly returns the YYYY-MM-DD prefix of a timestamp string.
func dateOnly(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

// extractRepoURL returns a repo URL from project_urls using a case-insensitive
// priority lookup. Returns empty if no candidate found.
func extractRepoURL(urls map[string]string) string {
	if len(urls) == 0 {
		return ""
	}
	lower := make(map[string]string, len(urls))
	for k, v := range urls {
		lower[strings.ToLower(k)] = v
	}
	for _, key := range []string{"source", "source code", "repository", "homepage", "github"} {
		if v, ok := lower[key]; ok && v != "" {
			return v
		}
	}
	return ""
}

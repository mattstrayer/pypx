package handler

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/enrichment"
	"github.com/pypx/api/internal/markdown"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/rst"
	"github.com/pypx/api/internal/safego"
	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/textfmt"
	"golang.org/x/sync/singleflight"
)

const (
	packageTTL = time.Hour
	// packageWorkTimeout bounds one shared package fetch. It exceeds the PyPI
	// client's own 15 s timeout so that timeout is the one that fires.
	packageWorkTimeout = 20 * time.Second
)

// FileInfo is a flattened representation of a single release file.
type FileInfo struct {
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`
	PackageType string `json:"package_type"`
	PythonVer   string `json:"python_version"`
	UploadTime  string `json:"upload_time"`
}

// PackageResponse is the flattened package metadata returned by the API.
type PackageResponse struct {
	Name             string                       `json:"name"`
	Version          string                       `json:"version"`
	Summary          string                       `json:"summary"`
	Description      string                       `json:"description"`
	DescType         string                       `json:"description_content_type"`
	DescriptionHTML  string                       `json:"description_html"`
	License          string                       `json:"license"`
	Author           string                       `json:"author"`
	AuthorEmail      string                       `json:"author_email"`
	HomePage         string                       `json:"home_page"`
	RequiresPython   string                       `json:"requires_python"`
	RequiresDist     []string                     `json:"requires_dist"`
	ProjectURLs      map[string]string            `json:"project_urls"`
	Classifiers      []string                     `json:"classifiers"`
	LatestFiles      []FileInfo                   `json:"latest_files"`
	InstallSize      int64                        `json:"install_size"`
	ModuleFormat     string                       `json:"module_format"`
	PythonVersions   enrichment.PythonVersionInfo `json:"python_versions"`
	Dependencies     enrichment.DependencyTree    `json:"dependencies"`
	PlatformCoverage enrichment.PlatformCoverage  `json:"platform_coverage"`
	ReleaseCadence   enrichment.ReleaseCadence    `json:"release_cadence"`
	Maintainers      []enrichment.Maintainer      `json:"maintainers"`
	PyPIRoles        []pypi.ProjectRole           `json:"pypi_roles,omitempty"`
	DocURL           string                       `json:"doc_url"`
}

// PackageHandler serves package metadata requests.
type PackageHandler struct {
	pypiClient    *pypi.Client
	cache         cache.Cacher
	index         *search.Index
	releaseSource ReleaseSource
	sf            singleflight.Group
	// workTimeout bounds one shared fetch. Tests shorten it.
	workTimeout time.Duration
}

// PackageOption configures a PackageHandler.
type PackageOption func(*PackageHandler)

// WithSearchIndex makes the handler record the summary and keywords of every
// package it reads from PyPI in the search index, so a visited package is
// findable by description even before the worker's backfill reaches it.
func WithSearchIndex(idx *search.Index) PackageOption {
	return func(h *PackageHandler) { h.index = idx }
}

// WithReleaseSource selects the rollout mode for package release data.
func WithReleaseSource(source ReleaseSource) PackageOption {
	return func(h *PackageHandler) { h.releaseSource = source }
}

// NewPackageHandler creates a new PackageHandler.
func NewPackageHandler(pypiClient *pypi.Client, c cache.Cacher, opts ...PackageOption) *PackageHandler {
	h := &PackageHandler{pypiClient: pypiClient, cache: c, workTimeout: packageWorkTimeout}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// recordSearchDetails writes what PyPI says about a package to the search
// index. A failure is logged and dropped: the page does not depend on it, and
// the next fetch or the worker's backfill tries again.
func (h *PackageHandler) recordSearchDetails(resp *pypi.PyPIResponse) {
	if h.index == nil {
		return
	}
	d := search.PackageDetails{Name: resp.Info.Name, Summary: resp.Info.Summary, Keywords: resp.Info.Keywords}
	if err := h.index.UpsertDetails(d, time.Now()); err != nil {
		log.Printf("packages: record %q in search index: %v", d.Name, err)
	}
}

// VersionInfo is a summary of a single release version.
type VersionInfo struct {
	Version      string     `json:"version"`
	InstallSize  int64      `json:"install_size"`
	ModuleFormat string     `json:"module_format"`
	UploadTime   string     `json:"upload_time"`
	Files        []FileInfo `json:"files"`
	// Yanked is set when PyPI marked every file of the release yanked (PEP 592);
	// YankedReason is the maintainer's reason, when they gave one.
	Yanked       bool   `json:"yanked,omitempty"`
	YankedReason string `json:"yanked_reason,omitempty"`
}

// loadPackage reads the raw PyPI response through the cache.
func (h *PackageHandler) loadPackage(ctx context.Context, name string, opts ...cache.LoadOption) (*pypi.PyPIResponse, bool, error) {
	resp, entry, err := cache.LoadJSON(ctx, h.cache, "raw:"+pypi.NormalizeName(name), packageTTL, func(ctx context.Context) (*pypi.PyPIResponse, bool, error) {
		resp, err := h.pypiClient.FetchPackage(ctx, name)
		if err == nil {
			h.recordSearchDetails(resp)
		}
		return resp, false, err
	}, opts...)
	if err != nil {
		return nil, false, err
	}
	if resp == nil {
		return nil, false, errors.New("packages: cached raw response is null")
	}
	return resp, entry.Fresh, nil
}

// FetchPackage serves stale metadata while its refresh runs.
func (h *PackageHandler) FetchPackage(ctx context.Context, name string) (*pypi.PyPIResponse, error) {
	resp, _, err := h.loadPackage(ctx, name)
	return resp, err
}

func (h *PackageHandler) fetchPackageWithReleases(ctx context.Context, name string, opts ...cache.LoadOption) (*pypi.PyPIResponse, bool, error) {
	resp, _, releasesFresh, err := h.loadPackageWithReleases(ctx, name, opts...)
	return resp, releasesFresh, err
}

func (h *PackageHandler) loadPackageWithReleases(ctx context.Context, name string, opts ...cache.LoadOption) (resp *pypi.PyPIResponse, rawFresh, releasesFresh bool, err error) {
	resp, rawFresh, err = h.loadPackage(ctx, name, opts...)
	if err != nil {
		return nil, false, false, err
	}
	resp, releasesFresh = h.withReleases(ctx, name, resp, opts...)
	return resp, rawFresh, releasesFresh, nil
}

func (h *PackageHandler) withReleases(ctx context.Context, name string, metadata *pypi.PyPIResponse, opts ...cache.LoadOption) (*pypi.PyPIResponse, bool) {
	r := releaseReader{client: h.pypiClient, cache: h.cache, source: h.releaseSource}
	resp := *metadata
	var fresh bool
	resp.Releases, fresh = r.read(ctx, name, metadata.Releases, opts...)
	return &resp, fresh
}

// fetchPackageForce fetches from PyPI and updates the raw cache, bypassing any
// cached value. Used for background revalidation.
func (h *PackageHandler) fetchPackageForce(ctx context.Context, name string) (*pypi.PyPIResponse, error) {
	resp, err := h.pypiClient.FetchPackage(ctx, name)
	if err != nil {
		return nil, err
	}
	h.recordSearchDetails(resp)

	cacheKey := "raw:" + pypi.NormalizeName(name)
	if encoded, err := json.Marshal(resp); err == nil {
		h.cache.Set(cacheKey, encoded, packageTTL) //nolint:errcheck
	}

	return resp, nil
}

// packageName reads the {name} route parameter and returns its PEP 503
// normalized form, so every spelling of a project shares one cache entry and
// one upstream fetch. An invalid name gets a 400 and ok false; the caller
// returns at once.
func packageName(w http.ResponseWriter, r *http.Request) (name string, ok bool) {
	return normalizedPackageName(w, chi.URLParam(r, "name"))
}

// normalizedPackageName is packageName for a name already read from the route,
// such as the one left after Serve cuts the ".txt" suffix.
func normalizedPackageName(w http.ResponseWriter, raw string) (name string, ok bool) {
	if !validateName(w, raw) {
		return "", false
	}
	return pypi.NormalizeName(raw), true
}

// validateName rejects invalid package names with a 400 response and returns
// false so the caller can return immediately. It leaves the name as typed,
// for a response that echoes it; keys and upstream calls normalize it.
func validateName(w http.ResponseWriter, name string) bool {
	if err := pypi.ValidateName(name); err != nil {
		http.Error(w, "invalid package name", http.StatusBadRequest)
		return false
	}
	return true
}

// Serve handles GET /api/packages/{name} and its plain-text twin,
// GET /api/packages/{name}.txt. chi cannot match a "{name}.txt" pattern when
// the name has a dot: zope.interface.txt reaches "{name}" whole. So the route
// is registered once and the suffix is read here. No PyPI project name ends in
// ".txt", so the suffix never belongs to the name.
func (h *PackageHandler) Serve(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if base, ok := strings.CutSuffix(name, ".txt"); ok {
		h.getText(w, r, base)
		return
	}
	h.get(w, r, name)
}

// Get handles GET /api/packages/{name}.
func (h *PackageHandler) Get(w http.ResponseWriter, r *http.Request) {
	h.get(w, r, chi.URLParam(r, "name"))
}

func (h *PackageHandler) get(w http.ResponseWriter, r *http.Request, raw string) {
	name, ok := normalizedPackageName(w, raw)
	if !ok {
		return
	}
	cacheKey := "pkg:" + name
	if h.releaseSource == ReleasesSimple || h.releaseSource == ReleasesCompare {
		cacheKey = "pkg:" + string(h.releaseSource) + ":" + name
	}

	// Check cache.
	if data, fresh, err := h.cache.Get(cacheKey, packageTTL); err == nil && data != nil {
		w.Header().Set("Cache-Control", packageCacheControl(fresh))
		w.Header().Set("Content-Type", "application/json")
		var pkg PackageResponse
		if json.Unmarshal(data, &pkg) == nil {
			data, _ = json.Marshal(normalizePackageResponse(pkg))
		}
		w.Write(data) //nolint:errcheck

		if !fresh {
			// Serve stale data immediately and refresh in the background.
			// cache.RefreshInBackground deduplicates concurrent refreshes for
			// the same key via singleflight.
			cache.RefreshInBackground(h.cache, cacheKey, packageTTL, func() ([]byte, error) {
				resp, err := h.fetchPackageForce(context.Background(), name)
				if err != nil {
					return nil, err
				}
				resp, fresh := h.withReleases(context.Background(), name, resp, cache.RefetchStale())
				if !fresh {
					return nil, errors.New("packages: simple release index is not fresh")
				}
				return json.Marshal(buildPackageResponse(resp))
			})
		}
		return
	}

	// Cache miss — fetch, enrich, and cache. singleflight collapses concurrent
	// misses for the same package into one upstream call. The shared call runs
	// on its own context, because the first caller's request context ends when
	// that visitor leaves, which would fail every visitor waiting on the same
	// call. Each caller stops waiting when its own request ends.
	ctx := r.Context()
	ch := h.sf.DoChan(cacheKey, func() (v any, err error) {
		// singleflight runs this on its own goroutine, which chi's Recoverer
		// does not cover, and ends the process on a panic that escapes it.
		defer func() {
			if p := recover(); p != nil {
				safego.Recovered("PackageHandler.Get", p)
				err = safego.ErrPanicked
			}
		}()
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.workTimeout)
		defer cancel()
		// RefetchStale can still return stale metadata if the refresh fails or
		// the raw key is in backoff. Do not start a fresh page TTL from it.
		resp, rawFresh, releasesFresh, err := h.loadPackageWithReleases(workCtx, name, cache.RefetchStale())
		if err != nil {
			return nil, err
		}
		fresh := rawFresh && releasesFresh
		pkg := buildPackageResponse(resp)
		b, err := json.Marshal(pkg)
		if err != nil {
			return nil, err
		}
		if fresh {
			h.cache.Set(cacheKey, b, packageTTL) //nolint:errcheck
		}
		return cache.Value{Data: b, Partial: !fresh}, nil
	})
	var res singleflight.Result
	select {
	case res = <-ch:
	case <-ctx.Done():
		// This caller is gone, or the route's timeout middleware has answered.
		return
	}
	if res.Err != nil {
		if errors.Is(res.Err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}

	value, ok := res.Val.(cache.Value)
	if !ok || value.Data == nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", packageCacheControl(!value.Partial))
	w.Header().Set("Content-Type", "application/json")
	w.Write(value.Data) //nolint:errcheck
}

// packageCacheControl gives caches a shorter lifetime for a stale answer
// so they ask again soon after the refresh lands.
func packageCacheControl(fresh bool) string {
	if fresh {
		return "public, max-age=3600"
	}
	return "public, max-age=60"
}

// GetDependencies handles GET /api/packages/{name}/dependencies.
func (h *PackageHandler) GetDependencies(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}

	pkg, fresh, err := h.loadPackage(r.Context(), name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}

	tree := enrichment.ParseDependencies(pkg.Info.RequiresDist)

	encoded, err := json.Marshal(tree)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", packageCacheControl(fresh))
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

// GetVersions handles GET /api/packages/{name}/versions.
func (h *PackageHandler) GetVersions(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}

	resp, rawFresh, releasesFresh, err := h.loadPackageWithReleases(r.Context(), name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}

	versions := make([]VersionInfo, 0, len(resp.Releases))
	for version, releaseFiles := range resp.Releases {
		if len(releaseFiles) == 0 {
			continue
		}

		files := make([]FileInfo, 0, len(releaseFiles))
		uploadTime := ""
		for _, f := range releaseFiles {
			files = append(files, FileInfo{
				Filename:    f.Filename,
				Size:        f.Size,
				PackageType: f.PackageType,
				PythonVer:   f.PythonVer,
				UploadTime:  f.UploadTime,
			})
			if uploadTime == "" {
				uploadTime = f.UploadTime
			}
		}

		yanked, yankedReason := pypi.YankStatus(releaseFiles)
		versions = append(versions, VersionInfo{
			Version:      version,
			InstallSize:  enrichment.ExtractInstallSize(releaseFiles),
			ModuleFormat: enrichment.ExtractModuleFormat(releaseFiles),
			UploadTime:   uploadTime,
			Files:        files,
			Yanked:       yanked,
			YankedReason: yankedReason,
		})
	}

	// Sort by upload_time descending (newest first). Empty strings sort last.
	sort.Slice(versions, func(i, j int) bool {
		return versions[i].UploadTime > versions[j].UploadTime
	})

	encoded, err := json.Marshal(versions)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", packageCacheControl(rawFresh && releasesFresh))
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

// normalizeLicense extracts a short license name from PyPI metadata.
// It prefers license_expression (SPDX), then classifiers, then the raw
// license field (if short), and falls back to the first line of a long
// license if it looks like a known name.
func normalizeLicense(info pypi.PackageInfo) string {
	// 1. Prefer the modern SPDX license_expression field.
	if expr := strings.TrimSpace(info.LicenseExpression); expr != "" {
		return expr
	}

	// 2. Extract from classifiers (e.g. "License :: OSI Approved :: BSD License").
	for _, c := range info.Classifiers {
		if strings.HasPrefix(c, "License :: ") {
			parts := strings.Split(c, " :: ")
			if len(parts) >= 3 {
				// Use the most specific part (last segment).
				return parts[len(parts)-1]
			}
		}
	}

	// 3. If the raw license field is short, use it as-is.
	raw := strings.TrimSpace(info.License)
	if raw != "" && len(raw) <= 128 {
		return raw
	}

	// 4. For long license text, try the first non-empty line as a heuristic
	//    (many packages put "BSD 3-Clause License\n\nCopyright ...").
	if raw != "" {
		for _, line := range strings.SplitN(raw, "\n", 5) {
			line = strings.TrimSpace(line)
			if line != "" && len(line) <= 80 {
				return line
			}
			// Stop if we hit a long line — it's the license body.
			if len(line) > 80 {
				break
			}
		}
	}

	return ""
}

// maxRenderedDescription caps the description bytes either renderer receives.
// A longer description is cut before rendering, so a hostile one costs a fixed
// amount of CPU and a fixed-size response. It is the cap on the renderers'
// input, not on the raw Description field.
const maxRenderedDescription = 512 << 10

// descriptionCutWindow is how far back from the cap a cut looks for a line
// break. A description with no break inside it is cut at the cap itself.
const descriptionCutWindow = 4 << 10

// cutDescription returns desc unchanged when it fits the render cap. Otherwise
// it returns a prefix that ends at a line break near the cap, or at the last
// whole rune before it, and reports true.
func cutDescription(desc string) (string, bool) {
	if len(desc) <= maxRenderedDescription {
		return desc, false
	}
	cut := maxRenderedDescription
	if nl := strings.LastIndexByte(desc[:cut], '\n'); nl >= cut-descriptionCutWindow {
		cut = nl
	}
	for cut > 0 && !utf8.RuneStart(desc[cut]) {
		cut--
	}
	return desc[:cut], true
}

// renderDescription renders a package description to HTML for the page. A
// description over maxRenderedDescription is cut and followed by a notice that
// links to the project on PyPI.
func renderDescription(info pypi.PackageInfo) string {
	desc, cut := cutDescription(info.Description)

	var out string
	switch {
	case strings.Contains(info.DescriptionType, "text/markdown"):
		out, _ = markdown.RenderSafe(desc)
	case strings.Contains(info.DescriptionType, "text/x-rst"),
		strings.Contains(info.DescriptionType, "text/x-restructuredtext"):
		out, _ = rst.Render(desc)
	case info.DescriptionType == "" && looksLikeRST(desc):
		out, _ = rst.Render(desc)
	case info.DescriptionType == "":
		out, _ = markdown.RenderSafe(desc)
	}

	if cut {
		out += `<p><em>This description is too long to show in full. Read the rest on <a href="` +
			html.EscapeString("https://pypi.org/project/"+url.PathEscape(info.Name)+"/") + `">PyPI</a>.</em></p>` + "\n"
	}
	return out
}

// buildPackageResponse builds the full JSON response for a package page,
// including the rendered description.
func buildPackageResponse(r *pypi.PyPIResponse) PackageResponse {
	pkg := buildPackageMetadata(r)
	pkg.DescriptionHTML = renderDescription(r.Info)
	return pkg
}

// buildPackageMetadata builds every PackageResponse field except
// DescriptionHTML. The plain-text, summary and compare endpoints read none of
// the rendered HTML, so they call this and skip the render.
func buildPackageMetadata(r *pypi.PyPIResponse) PackageResponse {
	info := r.Info

	files := make([]FileInfo, 0, len(r.URLs))
	for _, f := range r.URLs {
		files = append(files, FileInfo{
			Filename:    f.Filename,
			Size:        f.Size,
			PackageType: f.PackageType,
			PythonVer:   f.PythonVer,
			UploadTime:  f.UploadTime,
		})
	}

	result := PackageResponse{
		Name:             info.Name,
		Version:          info.Version,
		Summary:          info.Summary,
		Description:      info.Description,
		DescType:         info.DescriptionType,
		License:          normalizeLicense(info),
		Author:           info.Author,
		AuthorEmail:      info.AuthorEmail,
		HomePage:         info.HomePage,
		RequiresPython:   info.RequiresPython,
		RequiresDist:     info.RequiresDist,
		ProjectURLs:      info.ProjectURLs,
		Classifiers:      info.Classifiers,
		LatestFiles:      files,
		InstallSize:      enrichment.ExtractInstallSize(r.URLs),
		ModuleFormat:     enrichment.ExtractModuleFormat(r.URLs),
		PythonVersions:   enrichment.ExtractPythonVersions(info.RequiresPython),
		Dependencies:     enrichment.ParseDependencies(info.RequiresDist),
		PlatformCoverage: enrichment.ExtractPlatformCoverage(r.URLs),
		ReleaseCadence:   enrichment.ComputeReleaseCadence(r.Releases),
		Maintainers:      enrichment.ParseMaintainers(info),
		PyPIRoles:        r.Ownership.Roles,
		DocURL:           enrichment.ExtractDocURL(info.ProjectURLs),
	}
	return normalizePackageResponse(result)
}

func normalizePackageResponse(p PackageResponse) PackageResponse {
	p.RequiresDist = nonNil(p.RequiresDist)
	p.Classifiers = nonNil(p.Classifiers)
	p.LatestFiles = nonNil(p.LatestFiles)
	p.Maintainers = nonNil(p.Maintainers)
	p.ReleaseCadence.QuarterlyCounts = nonNil(p.ReleaseCadence.QuarterlyCounts)
	p.Dependencies.Required = nonNil(p.Dependencies.Required)
	if p.Dependencies.Extras == nil {
		p.Dependencies.Extras = map[string][]enrichment.Dependency{}
	}
	for k, v := range p.Dependencies.Extras {
		p.Dependencies.Extras[k] = nonNil(v)
	}
	if p.ProjectURLs == nil {
		p.ProjectURLs = map[string]string{}
	}
	return p
}

// packageInputFrom converts a PackageResponse (the JSON shape) into the
// textfmt.PackageInput shape used by text renderers. Defined here to
// avoid an import cycle (textfmt cannot import handler).
func packageInputFrom(p PackageResponse) textfmt.PackageInput {
	return textfmt.PackageInput{
		Name:             p.Name,
		Version:          p.Version,
		Summary:          p.Summary,
		License:          p.License,
		Author:           p.Author,
		HomePage:         p.HomePage,
		RequiresPython:   p.RequiresPython,
		InstallSize:      p.InstallSize,
		ModuleFormat:     p.ModuleFormat,
		DocURL:           p.DocURL,
		ProjectURLs:      p.ProjectURLs,
		PythonVersions:   p.PythonVersions,
		Dependencies:     p.Dependencies,
		PlatformCoverage: p.PlatformCoverage,
		ReleaseCadence:   p.ReleaseCadence,
		Maintainers:      p.Maintainers,
	}
}

// looksLikeRST returns true if the description appears to be reStructuredText
// based on common RST-specific syntax. Used as a fallback when description_content_type is absent.
func looksLikeRST(desc string) bool {
	// RST directives: ".. something::" or ".. image::" or ":target:", ":alt:"
	return strings.Contains(desc, ".. ") ||
		strings.Contains(desc, ":target:") ||
		strings.Contains(desc, ":alt:") ||
		strings.Contains(desc, ".. code-block::") ||
		strings.Contains(desc, ".. note::") ||
		strings.Contains(desc, ".. warning::")
}

// GetText handles GET /api/packages/{name}.txt — same data as Get but rendered
// as agent-friendly plain text via textfmt.
func (h *PackageHandler) GetText(w http.ResponseWriter, r *http.Request) {
	h.getText(w, r, chi.URLParam(r, "name"))
}

func (h *PackageHandler) getText(w http.ResponseWriter, r *http.Request, raw string) {
	name, ok := normalizedPackageName(w, raw)
	if !ok {
		return
	}

	resp, rawFresh, releasesFresh, err := h.loadPackageWithReleases(r.Context(), name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}

	pkg := buildPackageMetadata(resp)
	input := packageInputFrom(pkg)
	w.Header().Set("Cache-Control", packageCacheControl(rawFresh && releasesFresh))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(textfmt.FormatPackage(&input))) //nolint:errcheck
}

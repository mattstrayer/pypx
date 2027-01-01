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
	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/textfmt"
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

// packageData is a package's PyPI metadata with its release history in
// Resp.Releases, and how fresh each of the two inputs was when it was read.
type packageData struct {
	Resp *pypi.PyPIResponse

	// RawFresh is the freshness of the raw:{name} row, PyPI's JSON metadata.
	RawFresh bool

	// ReleasesFresh is false when the release history came from a stale Simple
	// index, or from the JSON fallback in Simple mode. In JSON and compare modes
	// the history is the JSON metadata's own, which RawFresh already covers.
	ReleasesFresh bool
}

// Fresh reports whether both inputs were fresh. A response that shows the
// metadata, the release history or anything computed from either may be kept
// for the full hour, or stored as a fresh row, only when it is true.
func (d packageData) Fresh() bool {
	return d.RawFresh && d.ReleasesFresh
}

// loadPackageData reads the metadata and the release history through the cache.
func (h *PackageHandler) loadPackageData(ctx context.Context, name string, opts ...cache.LoadOption) (packageData, error) {
	resp, rawFresh, err := h.loadPackage(ctx, name, opts...)
	if err != nil {
		return packageData{}, err
	}
	resp, releasesFresh := h.withReleases(ctx, name, resp, opts...)
	return packageData{Resp: resp, RawFresh: rawFresh, ReleasesFresh: releasesFresh}, nil
}

func (h *PackageHandler) withReleases(ctx context.Context, name string, metadata *pypi.PyPIResponse, opts ...cache.LoadOption) (*pypi.PyPIResponse, bool) {
	r := releaseReader{client: h.pypiClient, cache: h.cache, source: h.releaseSource}
	resp := *metadata
	var fresh bool
	resp.Releases, fresh = r.read(ctx, name, metadata.Releases, opts...)
	return &resp, fresh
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

	entry, err := cache.Load(r.Context(), h.cache, cacheKey, packageTTL, func(ctx context.Context) (cache.Value, error) {
		// RefetchStale asks PyPI again for a stale raw row, but still returns
		// that row when the fetch fails or the raw key is waiting after a
		// failed one. A page built from it is Partial, so it is not stored.
		data, err := h.loadPackageData(ctx, name, cache.RefetchStale())
		if err != nil {
			return cache.Value{}, err
		}
		b, err := json.Marshal(buildPackageResponse(data.Resp))
		if err != nil {
			return cache.Value{}, err
		}
		return cache.Value{Data: b, Partial: !data.Fresh()}, nil
	}, cache.Timeout(h.workTimeout))
	if err != nil {
		switch {
		case r.Context().Err() != nil:
			// This caller is gone, or the route's timeout middleware has answered.
		case errors.Is(err, pypi.ErrNotFound):
			http.Error(w, "package not found", http.StatusNotFound)
		default:
			http.Error(w, "failed to fetch package", http.StatusBadGateway)
		}
		return
	}

	// A row stored before every list and map was sent as [] or {} may hold null
	// for one, which the response contract does not allow.
	data := entry.Data
	var pkg PackageResponse
	if json.Unmarshal(data, &pkg) == nil {
		data, _ = json.Marshal(normalizePackageResponse(pkg))
	}
	w.Header().Set("Cache-Control", packageCacheControl(entry.Fresh))
	w.Header().Set("Content-Type", "application/json")
	w.Write(data) //nolint:errcheck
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

	data, err := h.loadPackageData(r.Context(), name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}

	versions := make([]VersionInfo, 0, len(data.Resp.Releases))
	for version, releaseFiles := range data.Resp.Releases {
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

	w.Header().Set("Cache-Control", packageCacheControl(data.Fresh()))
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

	data, err := h.loadPackageData(r.Context(), name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}

	pkg := buildPackageMetadata(data.Resp)
	input := packageInputFrom(pkg)
	w.Header().Set("Cache-Control", packageCacheControl(data.Fresh()))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(textfmt.FormatPackage(&input))) //nolint:errcheck
}

package handler

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/changelog"
	gh "github.com/pypx/api/internal/github"
	"github.com/pypx/api/internal/gitlab"
	"github.com/pypx/api/internal/markdown"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/textfmt"
)

const changelogTTL = 7 * 24 * time.Hour

// ChangelogResponse is the JSON shape returned to the frontend.
type ChangelogResponse struct {
	Package string            `json:"package"`
	Source  string            `json:"source"`
	RepoURL string            `json:"repo_url"`
	Entries []changelog.Entry `json:"entries"`
}

// ChangelogHandler handles GET /api/packages/{name}/changelog.
type ChangelogHandler struct {
	github *gh.Client
	gitlab *gitlab.Client
	cache  cache.Cacher
	pkg    packageFetcher
}

// NewChangelogHandler creates a new ChangelogHandler.
func NewChangelogHandler(ghClient *gh.Client, glClient *gitlab.Client, c cache.Cacher, pkgHandler packageFetcher) *ChangelogHandler {
	return &ChangelogHandler{
		github: ghClient,
		gitlab: glClient,
		cache:  c,
		pkg:    pkgHandler,
	}
}

// changelogResult is one answer from fetchChangelog.
type changelogResult struct {
	resp    ChangelogResponse
	encoded []byte
	// fresh is true when the answer is complete and within its TTL, so a client
	// may keep it for the full TTL.
	fresh bool
	// partial is true when a source failed or the build ran out of time, so the
	// answer may lack entries a later try would find.
	partial bool
}

// fetchChangelog returns changelog data for a package. A stale answer is
// returned at once and rebuilt in the background; a miss is built once however
// many visitors ask for it, on a context a closed tab cannot cancel. An answer
// built while a source failed is served but not stored as the 7-day answer.
func (h *ChangelogHandler) fetchChangelog(ctx context.Context, name string) (changelogResult, error) {
	cacheKey := "changelog:" + strings.ToLower(name)

	resp, entry, err := cache.LoadJSON(ctx, h.cache, cacheKey, changelogTTL, func(ctx context.Context) (ChangelogResponse, bool, error) {
		// Fetch PyPI package info to get project URLs.
		pypiResp, err := h.pkg.FetchPackage(ctx, name)
		if err != nil {
			return ChangelogResponse{}, false, err
		}
		resp, incomplete := h.buildResponse(ctx, pypiResp.Info.Name, pypiResp.Info.ProjectURLs)
		return resp, incomplete, nil
	})
	if err != nil {
		return changelogResult{}, err
	}
	return changelogResult{resp: resp, encoded: entry.Data, fresh: entry.Fresh, partial: entry.Partial}, nil
}

// changelogCacheControl lets a client keep a fresh answer for the full TTL and a
// stale or partial one for a minute.
func changelogCacheControl(fresh bool) string {
	if fresh {
		return "public, max-age=604800"
	}
	return "public, max-age=60"
}

// Get handles GET /api/packages/{name}/changelog.
func (h *ChangelogHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := pypi.ValidateName(name); err != nil {
		http.Error(w, "invalid package name", http.StatusBadRequest)
		return
	}

	res, err := h.fetchChangelog(r.Context(), name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", changelogCacheControl(res.fresh))
	w.Write(res.encoded) //nolint:errcheck
}

// GetText handles GET /api/packages/{name}/changelog.txt.
func (h *ChangelogHandler) GetText(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := pypi.ValidateName(name); err != nil {
		http.Error(w, "invalid package name", http.StatusBadRequest)
		return
	}

	res, err := h.fetchChangelog(r.Context(), name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			http.Error(w, "package not found", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}

	body := textfmt.FormatChangelog(&textfmt.ChangelogInput{
		Package: res.resp.Package,
		Source:  res.resp.Source,
		RepoURL: res.resp.RepoURL,
		Entries: res.resp.Entries,
	})

	w.Header().Set("Cache-Control", changelogCacheControl(res.fresh))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

// buildResponse constructs a ChangelogResponse from the repository's releases,
// then its changelog file, then its tags. incomplete is true when a source
// failed or ctx ended, so the response may lack what a later try would find.
func (h *ChangelogHandler) buildResponse(ctx context.Context, pkgName string, projectURLs map[string]string) (resp ChangelogResponse, incomplete bool) {
	// Detect GitHub.
	if owner, repo, ok := gh.ExtractGitHubRepo(projectURLs); ok {
		repoURL := "https://github.com/" + owner + "/" + repo
		// Tags cost a request per release, so they are consulted only when the
		// releases and the changelog file have nothing.
		reg := changelog.NewRegistry(
			gh.NewReleasesSource(h.github, owner, repo),
			gh.NewFileSource(h.github, owner, repo),
		).Then(gh.NewTagsSource(h.github, owner, repo))
		result := reg.Fetch(ctx)

		// Render markdown bodies to HTML.
		entries := renderHTML(result.Entries)

		return ChangelogResponse{
			Package: pkgName,
			Source:  result.Source,
			RepoURL: repoURL,
			Entries: entries,
		}, result.Incomplete
	}

	// Detect GitLab.
	if projectPath, repoURL, ok := gitlab.ExtractGitLabRepo(projectURLs); ok {
		reg := changelog.NewRegistry(
			gitlab.NewReleasesSource(h.gitlab, projectPath),
			gitlab.NewFileSource(h.gitlab, projectPath),
		).Then(gitlab.NewTagsSource(h.gitlab, projectPath))
		result := reg.Fetch(ctx)
		entries := renderHTML(result.Entries)

		return ChangelogResponse{
			Package: pkgName,
			Source:  result.Source,
			RepoURL: repoURL,
			Entries: entries,
		}, result.Incomplete
	}

	// No recognizable repo URL.
	return ChangelogResponse{
		Package: pkgName,
		Source:  "none",
		Entries: []changelog.Entry{},
	}, false
}

// changelogFetchError is the reason fetchChangelogSlice gives when the changelog
// could not be fetched completely. Unlike the other reasons it may pass.
const changelogFetchError = "fetch error"

// fetchChangelogSlice returns changelog entries for the package whose version
// falls in (from, to]. Versions are compared with compareVersions (defined in
// stubs.go). Returns (entries, "") on success or (nil, reason) on failure.
//
// Reasons:
//   - "no changelog source"   — no GitHub/GitLab repo or registry returned no entries
//   - "no entries in range"   — entries exist but none fall within (from, to]
//   - changelogFetchError     — package metadata fetch or registry fetch errored
//     or came back incomplete; a later try may succeed
func (h *ChangelogHandler) fetchChangelogSlice(ctx context.Context, name, from, to string) ([]changelog.Entry, string) {
	res, err := h.fetchChangelog(ctx, name)
	if err != nil || res.partial {
		return nil, changelogFetchError
	}
	resp := res.resp
	if len(resp.Entries) == 0 || resp.Source == "none" {
		return nil, "no changelog source"
	}

	out := make([]changelog.Entry, 0, len(resp.Entries))
	for _, e := range resp.Entries {
		if e.Version == "" {
			continue
		}
		// Include if from < e.Version <= to.
		if compareVersions(e.Version, from) <= 0 {
			continue
		}
		if compareVersions(e.Version, to) > 0 {
			continue
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, "no entries in range"
	}
	// Sort newest first by version. The upstream registry result is already
	// newest-first by published date in the typical case; this re-sort makes
	// the ordering explicit and resilient to source-specific quirks.
	sort.Slice(out, func(i, j int) bool {
		return compareVersions(out[i].Version, out[j].Version) > 0
	})
	return out, ""
}

// FetchChangelogSliceForTest is a test-only shim for fetchChangelogSlice.
// Production callers should use the unexported version.
func (h *ChangelogHandler) FetchChangelogSliceForTest(ctx context.Context, name, from, to string) ([]changelog.Entry, string) {
	return h.fetchChangelogSlice(ctx, name, from, to)
}

// Limits on what one changelog response carries. Any package can name a
// repository whose releases or changelog hold megabytes of text, and the
// response is rendered to HTML, JSON-encoded and cached whole.
const (
	// maxChangelogEntries keeps the newest entries; sources return newest first.
	maxChangelogEntries = 200
	// maxEntryBodyBytes cuts one entry's body.
	maxEntryBodyBytes = 32 << 10
	// maxChangelogBodyBytes bounds the bodies of all entries together, so 200
	// maximal entries cannot add up to 6 MiB of markdown to render.
	maxChangelogBodyBytes = 2 << 20
	// entryBodyTruncated ends a body that was cut at maxEntryBodyBytes.
	entryBodyTruncated = "\n\n[truncated]"
)

// limitEntries applies the changelog limits: at most maxChangelogEntries
// entries, each body cut to maxEntryBodyBytes, and entries dropped once their
// bodies together pass maxChangelogBodyBytes.
func limitEntries(entries []changelog.Entry) []changelog.Entry {
	if len(entries) > maxChangelogEntries {
		entries = entries[:maxChangelogEntries]
	}
	total := 0
	for i := range entries {
		body := entries[i].Body
		if len(body) > maxEntryBodyBytes {
			cut := maxEntryBodyBytes
			for cut > 0 && !utf8.RuneStart(body[cut]) {
				cut--
			}
			body = body[:cut] + entryBodyTruncated
			entries[i].Body = body
		}
		total += len(body)
		if total > maxChangelogBodyBytes {
			return entries[:i]
		}
	}
	return entries
}

// renderHTML limits the entries, then renders Body markdown to BodyHTML for
// each in-place. Callers use the returned slice.
func renderHTML(entries []changelog.Entry) []changelog.Entry {
	entries = limitEntries(entries)
	for i := range entries {
		if entries[i].Body != "" {
			html, err := markdown.RenderSafe(entries[i].Body)
			if err == nil {
				entries[i].BodyHTML = html
			}
		}
	}
	return entries
}

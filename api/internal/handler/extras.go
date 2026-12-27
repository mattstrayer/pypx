package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/conda"
	gh "github.com/pypx/api/internal/github"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/safego"
	"github.com/pypx/api/internal/textfmt"
)

const extrasTTL = 24 * time.Hour

// ExtrasResponse is the response for GET /api/packages/{name}/extras.
type ExtrasResponse struct {
	Package     string                `json:"package"`
	TypeSupport pypi.TypeSupport      `json:"type_support"`
	CondaForge  *conda.CondaForgeInfo `json:"conda_forge"`
	RepoInfo    *gh.RepoInfo          `json:"repo_info,omitempty"`
}

// ExtrasHandler serves type support, conda-forge, and GitHub repo data.
type ExtrasHandler struct {
	pypi   *pypi.Client
	conda  *conda.Client
	github *gh.Client
	pkg    packageFetcher
	cache  cache.Cacher
}

// NewExtrasHandler creates a new ExtrasHandler.
func NewExtrasHandler(pypiClient *pypi.Client, condaClient *conda.Client, ghClient *gh.Client, pkgHandler packageFetcher, c cache.Cacher) *ExtrasHandler {
	return &ExtrasHandler{pypi: pypiClient, conda: condaClient, github: ghClient, pkg: pkgHandler, cache: c}
}

// fetchExtras returns extras data for a package. A stale answer is returned at
// once and refreshed in the background; a miss is fetched once however many
// visitors ask for it. A lookup that failed leaves the answer partial: it is
// served, marked not fresh, and asked for again within minutes, not stored as
// the 24-hour answer. Returns the decoded response, its encoded JSON, and
// whether the answer is fresh.
func (h *ExtrasHandler) fetchExtras(ctx context.Context, name string) (*ExtrasResponse, []byte, bool, error) {
	cacheKey := "extras:" + strings.ToLower(name)

	resp, entry, err := cache.LoadJSON(ctx, h.cache, cacheKey, extrasTTL, func(ctx context.Context) (ExtrasResponse, bool, error) {
		return h.buildExtras(ctx, name)
	})
	if err != nil {
		return nil, nil, false, err
	}
	return &resp, entry.Data, entry.Fresh, nil
}

// buildExtras looks the package up on PyPI, conda-forge and GitHub. partial is
// true when a lookup failed, so a missing field may only mean the lookup did not
// answer; an upstream that answered "none" (no repo, not on conda-forge, no
// stubs) is not partial.
func (h *ExtrasHandler) buildExtras(ctx context.Context, name string) (resp ExtrasResponse, partial bool, err error) {
	// Fetch PyPI package info (cached, fast) to get project URLs for repo detection.
	var pypiResp *pypi.PyPIResponse
	if h.pkg != nil {
		var pkgErr error
		pypiResp, pkgErr = h.pkg.FetchPackage(ctx, name)
		if pkgErr != nil && !errors.Is(pkgErr, pypi.ErrNotFound) {
			partial = true
		}
	}

	// Fetch type support, conda info, and GitHub repo info in parallel.
	//
	// Each result starts as its own failure value, so a goroutine that panics
	// reads as "no data" rather than as an empty success.
	var (
		typeSupport = pypi.TypeSupport{Status: "untyped"}
		typeErr     = safego.ErrPanicked
		condaInfo   conda.CondaForgeInfo
		condaErr    = safego.ErrPanicked
		repoInfo    *gh.RepoInfo
		repoErr     = safego.ErrPanicked
		wg          sync.WaitGroup
	)

	wg.Add(3)
	safego.Go("extras.typeSupport", func() {
		defer wg.Done()
		typeSupport, typeErr = pypi.CheckTypeSupport(ctx, h.pypi, name)
	})
	safego.Go("extras.conda", func() {
		defer wg.Done()
		condaInfo, condaErr = h.conda.FetchCondaInfo(ctx, name)
	})
	safego.Go("extras.repoInfo", func() {
		defer wg.Done()
		// Having no repository to look up is an answer; only a failed lookup or a
		// panic, which leaves repoErr as it started, is not.
		if pypiResp == nil || h.github == nil {
			repoErr = nil
			return
		}
		owner, repo, ok := gh.ExtractGitHubRepo(pypiResp.Info.ProjectURLs)
		if !ok {
			repoErr = nil
			return
		}
		repoInfo, repoErr = h.github.FetchRepoInfo(ctx, owner, repo)
	})
	wg.Wait()

	// If not already typed via stubs, check for py.typed marker in the wheel.
	if typeSupport.Status != "typed" && pypiResp != nil {
		typedKey := "typed:" + strings.ToLower(name) + ":" + pypiResp.Info.Version
		if data, _, err := h.cache.Get(typedKey, 0); err == nil && data != nil {
			if string(data) == "1" {
				typeSupport.Status = "typed"
			}
		} else if wheelURL := pypi.ExtractWheelURL(pypiResp.URLs); wheelURL == "" {
			// No wheel to read: untyped for this version, which never changes.
			h.cache.Set(typedKey, []byte("0"), 0) //nolint:errcheck
		} else if typed, err := pypi.CheckPyTyped(ctx, h.pypi, wheelURL); err != nil {
			// The wheel could not be read, so "no py.typed" is not known; asking
			// again later is cheaper than remembering a guess for good.
			partial = true
		} else if typed {
			typeSupport.Status = "typed"
			h.cache.Set(typedKey, []byte("1"), 0) //nolint:errcheck
		} else {
			// The wheel was read and has no py.typed marker. Immutable per version.
			h.cache.Set(typedKey, []byte("0"), 0) //nolint:errcheck
		}
	}

	resp = ExtrasResponse{
		Package:     name,
		TypeSupport: typeSupport,
		RepoInfo:    repoInfo,
	}
	if condaErr == nil {
		resp.CondaForge = &condaInfo
	}
	return resp, partial || typeErr != nil || condaErr != nil || repoErr != nil, nil
}

// extrasCacheControl lets a client keep a fresh answer for the full TTL and a
// stale or partial one for a minute.
func extrasCacheControl(fresh bool) string {
	if fresh {
		return "public, max-age=86400"
	}
	return "public, max-age=60"
}

// Get handles GET /api/packages/{name}/extras.
func (h *ExtrasHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if !validateName(w, name) {
		return
	}

	_, encoded, fresh, err := h.fetchExtras(r.Context(), name)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", extrasCacheControl(fresh))
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

// GetText handles GET /api/packages/{name}/extras.txt.
func (h *ExtrasHandler) GetText(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if !validateName(w, name) {
		return
	}

	resp, _, fresh, err := h.fetchExtras(r.Context(), name)
	if err != nil {
		http.Error(w, "failed to fetch extras data", http.StatusInternalServerError)
		return
	}

	body := textfmt.FormatExtras(extrasResponseToInput(resp))

	w.Header().Set("Cache-Control", extrasCacheControl(fresh))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

// extrasResponseToInput converts an ExtrasResponse to a textfmt.ExtrasInput.
func extrasResponseToInput(resp *ExtrasResponse) *textfmt.ExtrasInput {
	in := &textfmt.ExtrasInput{
		Package:    resp.Package,
		TypeStatus: resp.TypeSupport.Status,
	}
	if resp.TypeSupport.Status == "stubs" {
		in.StubPackage = resp.TypeSupport.StubsPackage
	}
	if resp.CondaForge != nil && resp.CondaForge.Available {
		in.CondaAvailable = true
		in.CondaLatest = resp.CondaForge.Version
	}
	if resp.RepoInfo != nil {
		in.HasRepo = true
		in.RepoStars = resp.RepoInfo.Stars
		in.RepoForks = resp.RepoInfo.Forks
		in.RepoOpenIssues = resp.RepoInfo.OpenIssues
	}
	return in
}

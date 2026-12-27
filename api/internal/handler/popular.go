package handler

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/textfmt"
)

const popularTTL = 6 * time.Hour

// PopularHandler serves the top packages by download count.
type PopularHandler struct {
	index *search.Index
	cache cache.Cacher
}

// NewPopularHandler creates a new PopularHandler.
func NewPopularHandler(idx *search.Index, c cache.Cacher) *PopularHandler {
	return &PopularHandler{index: idx, cache: c}
}

// parsePopularLimit reads and clamps the "limit" query parameter, defaulting
// to 12 and capping at 50. Shared by Get and GetText.
func parsePopularLimit(r *http.Request) int {
	limit := 12
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit <= 0 {
		limit = 12
	}
	if limit > 50 {
		limit = 50
	}
	return limit
}

// resolvePopular obtains the top-by-downloads list for limit. A stale answer is
// returned at once and rebuilt in the background; a miss is built once however
// many visitors ask for it. This is the single cache entry ("popular:{limit}")
// shared by both Get and GetText, mirroring stats.go's resolveStats — GetText
// unmarshals the same JSON blob rather than keeping its own rendered-TSV entry.
// An empty list means downloads have not synced yet; it is served but held
// only briefly, so it does not lock in the empty state for the whole TTL.
func (h *PopularHandler) resolvePopular(ctx context.Context, limit int) (results []search.PackageEntry, encoded []byte, fresh, ok bool) {
	cacheKey := fmt.Sprintf("popular:%d", limit)

	results, entry, err := cache.LoadJSON(ctx, h.cache, cacheKey, popularTTL, func(ctx context.Context) ([]search.PackageEntry, bool, error) {
		results, err := h.index.TopByDownloads(ctx, limit)
		return results, len(results) == 0, err
	})
	if err != nil {
		log.Printf("popular: load %q: %v", cacheKey, err)
		return nil, nil, false, false
	}
	return results, entry.Data, entry.Fresh, true
}

// popularCacheControl lets a client keep a fresh list for the full TTL and a
// stale or empty one for a minute.
func popularCacheControl(fresh bool) string {
	if fresh {
		return "public, max-age=21600"
	}
	return "public, max-age=60"
}

// Get handles GET /api/popular?limit=12.
func (h *PopularHandler) Get(w http.ResponseWriter, r *http.Request) {
	limit := parsePopularLimit(r)

	_, encoded, fresh, ok := h.resolvePopular(r.Context(), limit)
	if !ok {
		http.Error(w, "failed to fetch popular packages", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", popularCacheControl(fresh))
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

// GetText handles GET /api/popular.txt?limit=12 — same data as Get but
// rendered as TSV via textfmt.FormatSearch, since search.PackageEntry is the
// shared shape between /api/search and /api/popular. It reads/populates the
// same "popular:{limit}" cache entry as Get rather than a separate
// "popular.txt:{limit}" entry.
func (h *PopularHandler) GetText(w http.ResponseWriter, r *http.Request) {
	limit := parsePopularLimit(r)

	results, _, fresh, ok := h.resolvePopular(r.Context(), limit)
	if !ok {
		http.Error(w, "failed to fetch popular packages", http.StatusInternalServerError)
		return
	}

	body := textfmt.FormatSearch(results)

	w.Header().Set("Cache-Control", popularCacheControl(fresh))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

package handler

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/textfmt"
)

// Search query limits. The command palette sends a package name or a few
// words; a longer query only ever costs the index more. FTS5 runs every token
// of the query over the whole index, so a 7 KB query of one common word kept
// SQLite busy for 6 seconds.
const (
	maxSearchQueryBytes  = 100
	maxSearchQueryTokens = 8
)

// searchQueryError returns why query is too long to search, or "" when it is
// within the limits.
func searchQueryError(query string) string {
	if len(query) > maxSearchQueryBytes {
		return "query parameter 'q' is too long (max " + strconv.Itoa(maxSearchQueryBytes) + " bytes)"
	}
	if len(strings.Fields(query)) > maxSearchQueryTokens {
		return "query parameter 'q' has too many words (max " + strconv.Itoa(maxSearchQueryTokens) + ")"
	}
	return ""
}

// searchFailed answers a failed search. When the request's context ended, the
// client left or the timeout middleware has fired, and that middleware sends
// the 504, so a 500 written here would be the wrong status and be sent first.
func searchFailed(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	log.Printf("search: query failed: %v", err)
	http.Error(w, "search failed", http.StatusInternalServerError)
}

// SearchHandler handles package search requests backed by an FTS5 index.
type SearchHandler struct {
	index *search.Index
}

// NewSearchHandler creates a SearchHandler using the provided index.
func NewSearchHandler(idx *search.Index) *SearchHandler {
	return &SearchHandler{index: idx}
}

// Search handles GET /api/search?q=<query>&limit=<n>.
func (h *SearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		http.Error(w, "query parameter 'q' is required", http.StatusBadRequest)
		return
	}
	if msg := searchQueryError(query); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}

	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit > 100 {
		limit = 100
	}
	if limit <= 0 {
		limit = 20
	}

	results, err := h.index.Search(r.Context(), query, limit)
	if err != nil {
		searchFailed(w, r, err)
		return
	}

	// Return empty array instead of null when there are no results.
	if results == nil {
		results = []search.PackageEntry{}
	}

	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(results) //nolint:errcheck
}

// SearchText handles GET /api/search.txt — same as Search but TSV output.
func (h *SearchHandler) SearchText(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		http.Error(w, "query parameter 'q' is required", http.StatusBadRequest)
		return
	}
	if msg := searchQueryError(query); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}

	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit > 100 {
		limit = 100
	}
	if limit <= 0 {
		limit = 20
	}

	results, err := h.index.Search(r.Context(), query, limit)
	if err != nil {
		searchFailed(w, r, err)
		return
	}

	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(textfmt.FormatSearch(results))) //nolint:errcheck
}

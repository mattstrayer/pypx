package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/search"
)

// A search query of a repeated common word kept SQLite busy for 6.4 s at 7 KB
// on a 200,000-package index, and nothing could cancel it. The command palette
// sends a package name or a few words, so longer queries get a 400.
func TestSearch_RefusesOversizedQueries(t *testing.T) {
	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if err := idx.Upsert(search.PackageEntry{Name: "requests", Summary: "HTTP for humans", Downloads: 1000}); err != nil {
		t.Fatal(err)
	}
	h := handler.NewSearchHandler(idx)

	tests := []struct {
		name string
		q    string
		want int
	}{
		{"exactly 100 bytes", strings.Repeat("a", 100), http.StatusOK},
		{"101 bytes", strings.Repeat("a", 101), http.StatusBadRequest},
		{"8 words", "one two three four five six seven eight", http.StatusOK},
		{"9 words", "one two three four five six seven eight nine", http.StatusBadRequest},
		{"7 KB of one common word", strings.Repeat("the ", 1750), http.StatusBadRequest},
		{"words split by tabs and newlines", "a\tb\nc d e f g h i", http.StatusBadRequest},
	}
	for _, tc := range tests {
		for _, endpoint := range []struct {
			path  string
			serve http.HandlerFunc
		}{
			{"/api/search", h.Search},
			{"/api/search.txt", h.SearchText},
		} {
			t.Run(tc.name+" "+endpoint.path, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, endpoint.path+"?q="+url.QueryEscape(tc.q), nil)
				w := httptest.NewRecorder()

				endpoint.serve(w, req)

				if w.Code != tc.want {
					t.Errorf("status = %d, want %d (body %q)", w.Code, tc.want, w.Body.String())
				}
			})
		}
	}
}

// When the request ends, SQLite stops the query. The timeout middleware has
// then already answered 504, so the handler must not write a 500 first.
func TestSearch_EndedRequestIsNotAnInternalError(t *testing.T) {
	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	h := handler.NewSearchHandler(idx)
	r := chi.NewRouter()
	r.Use(chimw.Timeout(time.Minute))
	r.Get("/api/search", h.Search)

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/search?q=requests", nil).WithContext(ctx)
	w := httptest.NewRecorder()

	r.ServeHTTP(w, req)

	if w.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504 from the timeout middleware (body %q)", w.Code, w.Body.String())
	}
}

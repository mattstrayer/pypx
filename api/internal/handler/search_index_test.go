package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
)

const pyyamlResponse = `{
	"info": {
		"name": "PyYAML",
		"version": "6.0.3",
		"summary": "YAML parser and emitter for Python",
		"keywords": "yaml, serialization",
		"description": "",
		"description_content_type": "",
		"license": "",
		"author": "",
		"author_email": "",
		"home_page": "",
		"requires_python": ">=3.8",
		"requires_dist": null,
		"project_urls": null,
		"classifiers": null
	},
	"releases": {},
	"urls": []
}`

// TestPackageGet_RecordsSummaryAndKeywordsForSearch covers making a visited
// package findable by description: a page fetch that reaches PyPI records the
// package's summary and keywords, under the registered spelling, and a cached
// fetch does not read PyPI again.
func TestPackageGet_RecordsSummaryAndKeywordsForSearch(t *testing.T) {
	var calls atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(pyyamlResponse))
	}))
	defer mock.Close()

	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("create cache: %v", err)
	}
	defer c.Close()
	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatalf("create index: %v", err)
	}
	defer idx.Close()
	if err := idx.UpsertBatch([]search.PackageEntry{{Name: "PyYAML", Downloads: 1_324_717_329}, {Name: "yamllint"}}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	h := handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(mock.URL)), c, handler.WithSearchIndex(idx))
	router := setupRouter(h)
	for i := 0; i < 2; i++ {
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/packages/pyyaml", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d: %s", i+1, rr.Code, rr.Body.String())
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("PyPI was called %d times, want 1", n)
	}

	for _, query := range []string{"emitter", "serialization"} {
		got, err := idx.Search(context.Background(), query, 5)
		if err != nil {
			t.Fatalf("Search(%q): %v", query, err)
		}
		if len(got) != 1 || got[0].Name != "PyYAML" || got[0].Downloads != 1_324_717_329 {
			t.Errorf("Search(%q) = %+v, want the PyYAML row with its downloads", query, got)
		}
	}
}

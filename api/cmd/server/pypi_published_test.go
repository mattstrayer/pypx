package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/conda"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
)

func publishedPyPIRouter(t *testing.T) http.Handler {
	t.Helper()
	fixtures := map[string]string{
		// PyPI responses from 2026-12-30, retaining only the fields or releases under test.
		"/pypi/httpx/json":       "testdata/httpx-ownership.json",
		"/pypi/packaging/json":   "testdata/packaging-distributions.json",
		"/simple/packaging/":     "testdata/packaging-simple.json",
		"/simple/typed-ast/":     "../../internal/pypi/testdata/simple-typed-ast.json",
		"/simple/sampleproject/": "testdata/pep-0792-sampleproject.json",
	}
	bodies := make(map[string][]byte, len(fixtures))
	for route, path := range fixtures {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		bodies[route] = body
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := bodies[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	client := pypi.NewClient(pypi.WithBaseURL(srv.URL))
	pkg := handler.NewPackageHandler(client, c)
	extras := handler.NewExtrasHandler(client, conda.NewClient(conda.WithBaseURL(srv.URL)), nil, pkg, c)
	return newRouter(apiHandlers{Package: pkg, Extras: extras}, func(next http.Handler) http.Handler { return next })
}

func readPublished[T any](t *testing.T, router http.Handler, path string) T {
	t.Helper()
	res := get(t, router, path, "application/json")
	if res.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, res.Code, res.Body.String())
	}
	var body T
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// Package pages need the index's account roles, not inferred names from the contact metadata.
func TestPackagePublishesPyPIOwnershipRoles(t *testing.T) {
	pkg := readPublished[handler.PackageResponse](t, publishedPyPIRouter(t), "/api/packages/httpx")
	want := []pypi.ProjectRole{{Role: "Owner", User: "lovelydinosaur"}, {Role: "Maintainer", User: "cagil"}}
	if !reflect.DeepEqual(pkg.PyPIRoles, want) {
		t.Fatalf("PyPI roles = %+v, want %+v", pkg.PyPIRoles, want)
	}
}

// PyPI currently omits the optional reason; the PEP's published JSON example covers its presence.
func TestExtrasPublishesOnlySuppliedStatusReason(t *testing.T) {
	router := publishedPyPIRouter(t)
	for _, tc := range []struct {
		name   string
		status string
		reason string
	}{
		{name: "typed-ast", status: "archived"},
		{name: "sampleproject", status: "quarantined", reason: "the project is haunted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := readPublished[struct {
				Status struct {
					Status string  `json:"status"`
					Reason *string `json:"reason"`
				} `json:"project_status"`
			}](t, router, "/api/packages/"+tc.name+"/extras")
			if body.Status.Status != tc.status {
				t.Fatalf("status = %q, want %q", body.Status.Status, tc.status)
			}
			if tc.reason == "" {
				if body.Status.Reason != nil {
					t.Fatalf("PyPI did not give a reason; got %q", *body.Status.Reason)
				}
			} else if body.Status.Reason == nil || *body.Status.Reason != tc.reason {
				t.Fatalf("reason = %v, want %q", body.Status.Reason, tc.reason)
			}
		})
	}
}

// Only show links for files in the requested release. The recorded sdist has
// provenance but does not have a PEP 658 metadata file.
func TestReleasePublishesPerDistributionLinks(t *testing.T) {
	links := readPublished[[]handler.ReleaseFileLinks](t, publishedPyPIRouter(t), "/api/packages/packaging/versions/26.4/files")
	want := []handler.ReleaseFileLinks{
		{
			Filename:      "packaging-26.4-py3-none-any.whl",
			MetadataURL:   "https://files.pythonhosted.org/packages/ba/7b/5504f91c9c2733f693d7759e50ede5d27119d4da7e5836c46d3b5ff81d56/packaging-26.4-py3-none-any.whl.metadata",
			ProvenanceURL: "https://pypi.org/integrity/packaging/26.4/packaging-26.4-py3-none-any.whl/provenance",
		},
		{
			Filename:      "packaging-26.4.tar.gz",
			ProvenanceURL: "https://pypi.org/integrity/packaging/26.4/packaging-26.4.tar.gz/provenance",
		},
	}
	if !reflect.DeepEqual(links, want) {
		t.Fatalf("file links = %+v, want %+v", links, want)
	}
}

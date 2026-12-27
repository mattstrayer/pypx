package pypi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pypx/api/internal/pypi"
)

func TestCheckTypeSupport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pypi/types-requests/json":
			w.WriteHeader(http.StatusOK)
		case "/pypi/requests-stubs/json":
			w.WriteHeader(http.StatusNotFound)
		case "/pypi/types-numpy/json":
			w.WriteHeader(http.StatusNotFound)
		case "/pypi/numpy-stubs/json":
			w.WriteHeader(http.StatusOK)
		case "/pypi/types-notstubs/json", "/pypi/notstubs-stubs/json":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tests := []struct {
		name        string
		pkg         string
		wantStatus  string
		wantStubPkg string
	}{
		{"types- prefix found", "requests", "stubs", "types-requests"},
		{"-stubs suffix found", "numpy", "stubs", "numpy-stubs"},
		{"no stubs found", "notstubs", "untyped", ""},
	}

	c := pypi.NewClient(pypi.WithBaseURL(srv.URL))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := pypi.CheckTypeSupport(context.Background(), c, tt.pkg)
			if err != nil {
				t.Fatalf("CheckTypeSupport() error = %v", err)
			}
			if got.Status != tt.wantStatus {
				t.Errorf("Status = %q, want %q", got.Status, tt.wantStatus)
			}
			if got.StubsPackage != tt.wantStubPkg {
				t.Errorf("StubsPackage = %q, want %q", got.StubsPackage, tt.wantStubPkg)
			}
		})
	}
}

// Source: the cache-refresh audit. A PyPI 503 on the stub lookup was read as
// "no stubs" and cached for a day.
func TestCheckTypeSupport_LookupFailureIsAnError(t *testing.T) {
	tests := []struct {
		name       string
		types      int // status for types-{name}
		stubs      int // status for {name}-stubs
		wantStatus string
		wantStub   string
		wantErr    bool
	}{
		{"both answer 404", http.StatusNotFound, http.StatusNotFound, "untyped", "", false},
		{"types- answers 503, -stubs 404", http.StatusServiceUnavailable, http.StatusNotFound, "untyped", "", true},
		{"types- answers 429, -stubs 404", http.StatusTooManyRequests, http.StatusNotFound, "untyped", "", true},
		{"types- answers 503 but -stubs exists", http.StatusServiceUnavailable, http.StatusOK, "stubs", "pkg-stubs", false},
		{"types- exists", http.StatusOK, http.StatusServiceUnavailable, "stubs", "types-pkg", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/pypi/types-pkg/json":
					w.WriteHeader(tt.types)
				case "/pypi/pkg-stubs/json":
					w.WriteHeader(tt.stubs)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			got, err := pypi.CheckTypeSupport(context.Background(), pypi.NewClient(pypi.WithBaseURL(srv.URL)), "pkg")
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got.Status != tt.wantStatus || got.StubsPackage != tt.wantStub {
				t.Errorf("got %+v, want status %q stubs %q", got, tt.wantStatus, tt.wantStub)
			}
		})
	}
}

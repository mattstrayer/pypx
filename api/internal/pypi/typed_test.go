package pypi_test

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pypx/api/internal/pypi"
)

// buildWheel creates an in-memory zip with the given filenames (empty contents).
func buildWheel(filenames ...string) []byte {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range filenames {
		fw, _ := w.Create(name)
		_ = fw
	}
	w.Close()
	return buf.Bytes()
}

func TestCheckPyTyped(t *testing.T) {
	// PEP 561: py.typed lives in the importable package directory, not .dist-info.
	withTyped := buildWheel(
		"requests-2.33.1.dist-info/METADATA",
		"requests/py.typed",
		"requests/__init__.py",
	)
	withoutTyped := buildWheel(
		"numpy-2.0.0.dist-info/METADATA",
		"numpy/__init__.py",
	)

	tests := []struct {
		name     string
		wheel    []byte
		wantSize int64 // 0 means use actual size, -1 means no Content-Length header
		want     bool
	}{
		{"py.typed present", withTyped, 0, true},
		{"py.typed absent", withoutTyped, 0, false},
		{"wheel over 50MB skipped", withTyped, 55 * 1024 * 1024, false},
		{"HEAD missing Content-Length", withTyped, -1, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				size := tt.wantSize
				if size == 0 {
					size = int64(len(tt.wheel))
				}
				if r.Method == http.MethodHead {
					if size >= 0 {
						w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
					}
					w.Header().Set("Accept-Ranges", "bytes")
					return
				}
				// Serve Range request.
				http.ServeContent(w, r, "wheel.whl", time.Time{}, bytes.NewReader(tt.wheel))
			}))
			defer srv.Close()

			c := pypi.NewClient(pypi.WithBaseURL(srv.URL))
			got, err := pypi.CheckPyTyped(context.Background(), c, srv.URL+"/wheel.whl")
			if err != nil {
				t.Fatalf("CheckPyTyped() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("CheckPyTyped() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Source: the cache-refresh audit. A wheel host that answered 503 was recorded
// as "no py.typed" for the version, for good, because the answer was cached with
// no expiry.
func TestCheckPyTyped_TransientFailureIsAnError(t *testing.T) {
	wheel := buildWheel("pkg-1.0.dist-info/METADATA", "pkg/__init__.py")

	tests := []struct {
		name    string
		headOK  bool
		status  int
		wantErr bool
	}{
		{"wheel host 503 on HEAD", false, http.StatusServiceUnavailable, true},
		{"wheel host 429 on HEAD", false, http.StatusTooManyRequests, true},
		{"wheel host 503 on range GET", true, http.StatusServiceUnavailable, true},
		{"wheel gone: 404 on HEAD is definitive", false, http.StatusNotFound, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead && tt.headOK {
					w.Header().Set("Content-Length", fmt.Sprint(len(wheel)))
					return
				}
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			got, err := pypi.CheckPyTyped(context.Background(), pypi.NewClient(pypi.WithBaseURL(srv.URL)), srv.URL+"/wheel.whl")
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got {
				t.Error("typed = true for a wheel that could not be read")
			}
		})
	}
}

func TestCheckPyTyped_UnreadableZipIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "wheel.whl", time.Time{}, bytes.NewReader([]byte("this is not a zip archive, only a truncated download")))
	}))
	defer srv.Close()

	_, err := pypi.CheckPyTyped(context.Background(), pypi.NewClient(pypi.WithBaseURL(srv.URL)), srv.URL+"/wheel.whl")
	if err == nil {
		t.Error("err = nil, want an error: the wheel could not be read")
	}
}

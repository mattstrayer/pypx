package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
)

// PYPX-18 audit, P12: compare gives the wheel lookup a short deadline, and a
// lookup cut short by it is not evidence the wheel lacks py.typed. Flask 3.0.3
// ships flask/py.typed; a "no marker" verdict cached for it would stick for
// that release forever.
func TestWithPyTyped_TimedOutLookupIsNotCachedAsNoMarker(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range []string{"flask/__init__.py", "flask/py.typed", "flask-3.0.3.dist-info/METADATA"} {
		if _, err := zw.Create(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	wheel := buf.Bytes()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprint(len(wheel)))
			return
		}
		http.ServeContent(w, r, "flask.whl", time.Time{}, bytes.NewReader(wheel))
	}))
	defer srv.Close()

	sqlite, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	c := cache.NewMemoryCache(sqlite, 100)

	client := pypi.NewClient(pypi.WithBaseURL(srv.URL))
	resp := &pypi.PyPIResponse{
		Info: pypi.PackageInfo{Name: "Flask", Version: "3.0.3"},
		URLs: []pypi.ReleaseFile{{
			PackageType: "bdist_wheel",
			Filename:    "flask-3.0.3-py3-none-any.whl",
			URL:         srv.URL + "/flask-3.0.3-py3-none-any.whl",
		}},
	}
	stubsOnly := pypi.TypeSupport{Status: "stubs", StubsPackage: "types-flask"}

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	got, partial := withPyTyped(expired, client, c, "flask", resp, stubsOnly)
	if got.Status != "stubs" || !partial {
		t.Fatalf("after a cancelled lookup got %q, partial %v, want the stubs status unchanged and partial", got.Status, partial)
	}

	got, partial = withPyTyped(context.Background(), client, c, "flask", resp, stubsOnly)
	if partial {
		t.Error("a lookup that read the wheel was reported partial")
	}
	if got.Status != "typed" {
		t.Errorf("after a fresh lookup status = %q, want typed", got.Status)
	}
	if got.StubsPackage != "types-flask" {
		t.Errorf("StubsPackage = %q, want types-flask kept beside typed", got.StubsPackage)
	}
}

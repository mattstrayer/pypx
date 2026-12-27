package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/pypi"
)

// serveRequestsFixture serves testdata/requests-releases.json, PyPI's JSON for
// requests trimmed to releases 2.31.0 to 2.32.3 (2.32.0 and 2.32.1 are yanked)
// with its ownership and maintainer fields intact.
// Releases named in drop are removed first.
func serveRequestsFixture(t *testing.T, drop ...string) *handler.PackageHandler {
	t.Helper()
	raw, err := os.ReadFile("testdata/requests-releases.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(drop) > 0 {
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		for _, v := range drop {
			delete(doc["releases"].(map[string]any), v)
		}
		if raw, err = json.Marshal(doc); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(raw) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return handler.NewPackageHandler(pypi.NewClient(pypi.WithBaseURL(srv.URL)), c)
}

// PYPX-18 audit, P12: requests 2.32.0 and 2.32.1 are yanked on PyPI, but the
// versions list showed them like any other release.
func TestGetVersions_MarksYankedReleases(t *testing.T) {
	h := serveRequestsFixture(t)
	rr := httptest.NewRecorder()
	setupRouter(h).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/packages/requests/versions", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}

	var versions []map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &versions); err != nil {
		t.Fatal(err)
	}
	byVersion := map[string]map[string]any{}
	for _, v := range versions {
		byVersion[v["version"].(string)] = v
	}
	if len(byVersion) != 5 {
		t.Fatalf("got %d versions, want 5", len(byVersion))
	}
	wantReason := "Yanked due to conflicts with CVE-2024-35195 mitigation"
	for _, v := range []string{"2.32.0", "2.32.1"} {
		if byVersion[v]["yanked"] != true {
			t.Errorf("%s: yanked = %v, want true", v, byVersion[v]["yanked"])
		}
		if byVersion[v]["yanked_reason"] != wantReason {
			t.Errorf("%s: yanked_reason = %q, want %q", v, byVersion[v]["yanked_reason"], wantReason)
		}
	}
	for _, v := range []string{"2.31.0", "2.32.2", "2.32.3"} {
		if _, ok := byVersion[v]["yanked"]; ok {
			t.Errorf("%s: yanked key present on a release PyPI did not yank", v)
		}
	}
}

// PYPX-18 audit, P12: yanked uploads counted as releases, so the last release
// date could be a release PyPI had withdrawn.
func TestGetPackage_CadenceIgnoresYankedReleases(t *testing.T) {
	// Without 2.32.2 and 2.32.3 the newest upload is yanked 2.32.1.
	h := serveRequestsFixture(t, "2.32.2", "2.32.3")
	rr := httptest.NewRecorder()
	setupRouter(h).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/packages/requests", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		ReleaseCadence struct {
			LastReleasedAt string `json:"last_released_at"`
		} `json:"release_cadence"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	// 2.32.1 (2024-05-20) is yanked, so the last release is 2.31.0.
	if got, want := body.ReleaseCadence.LastReleasedAt, "2023-05-22T15:12:42Z"; got != want {
		t.Errorf("last_released_at = %q, want %q", got, want)
	}
}

// PYPX-18 audit, P12: the Maintainers panel listed only Kenneth Reitz for
// requests; PyPI's maintainer_email names Ian Stapleton Cordasco and Nate
// Prewitt, who look after it now.
func TestGetPackage_MaintainersIncludeMaintainerFields(t *testing.T) {
	h := serveRequestsFixture(t)
	rr := httptest.NewRecorder()
	setupRouter(h).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/packages/requests", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Maintainers []struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"maintainers"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range body.Maintainers {
		names = append(names, m.Name)
	}
	want := "Ian Stapleton Cordasco,Nate Prewitt,Kenneth Reitz"
	if got := strings.Join(names, ","); got != want {
		t.Errorf("maintainers = %s, want %s", got, want)
	}
}

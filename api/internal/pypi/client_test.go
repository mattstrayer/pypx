package pypi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchPackage(t *testing.T) {
	expected := PyPIResponse{
		Info: PackageInfo{
			Name:           "requests",
			Version:        "2.31.0",
			Summary:        "Python HTTP for Humans.",
			License:        "Apache 2.0",
			Author:         "Kenneth Reitz",
			AuthorEmail:    "me@kennethreitz.org",
			RequiresPython: ">=3.7",
			RequiresDist:   []string{"charset-normalizer", "idna", "urllib3"},
			Classifiers:    []string{"Programming Language :: Python :: 3"},
			Keywords:       "http",
		},
		Releases: map[string][]ReleaseFile{
			"2.31.0": {
				{
					Filename:    "requests-2.31.0-py3-none-any.whl",
					URL:         "https://files.pythonhosted.org/packages/requests-2.31.0-py3-none-any.whl",
					Size:        62574,
					PackageType: "bdist_wheel",
					PythonVer:   "py3",
					UploadTime:  "2023-05-22T15:12:09.000000Z",
				},
			},
		},
		URLs: []ReleaseFile{
			{
				Filename:    "requests-2.31.0-py3-none-any.whl",
				URL:         "https://files.pythonhosted.org/packages/requests-2.31.0-py3-none-any.whl",
				Size:        62574,
				PackageType: "bdist_wheel",
			},
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/requests/json" {
			t.Errorf("unexpected path: got %q, want /pypi/requests/json", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(expected); err != nil {
			t.Errorf("failed to encode response: %v", err)
		}
	}))
	defer server.Close()

	client := NewClient(WithBaseURL(server.URL))
	got, err := client.FetchPackage(context.Background(), "requests")
	if err != nil {
		t.Fatalf("FetchPackage returned unexpected error: %v", err)
	}

	if got.Info.Name != expected.Info.Name {
		t.Errorf("Info.Name: got %q, want %q", got.Info.Name, expected.Info.Name)
	}
	if got.Info.Version != expected.Info.Version {
		t.Errorf("Info.Version: got %q, want %q", got.Info.Version, expected.Info.Version)
	}
	if got.Info.Summary != expected.Info.Summary {
		t.Errorf("Info.Summary: got %q, want %q", got.Info.Summary, expected.Info.Summary)
	}
	if got.Info.License != expected.Info.License {
		t.Errorf("Info.License: got %q, want %q", got.Info.License, expected.Info.License)
	}
	if got.Info.RequiresPython != expected.Info.RequiresPython {
		t.Errorf("Info.RequiresPython: got %q, want %q", got.Info.RequiresPython, expected.Info.RequiresPython)
	}
	if len(got.Info.RequiresDist) != len(expected.Info.RequiresDist) {
		t.Errorf("Info.RequiresDist length: got %d, want %d", len(got.Info.RequiresDist), len(expected.Info.RequiresDist))
	}
	if len(got.Releases) != len(expected.Releases) {
		t.Errorf("Releases length: got %d, want %d", len(got.Releases), len(expected.Releases))
	}
	if files, ok := got.Releases["2.31.0"]; !ok {
		t.Error("Releases missing key 2.31.0")
	} else if len(files) != 1 {
		t.Errorf("Releases[2.31.0] length: got %d, want 1", len(files))
	} else {
		f := files[0]
		if f.Filename != expected.Releases["2.31.0"][0].Filename {
			t.Errorf("ReleaseFile.Filename: got %q, want %q", f.Filename, expected.Releases["2.31.0"][0].Filename)
		}
		if f.Size != expected.Releases["2.31.0"][0].Size {
			t.Errorf("ReleaseFile.Size: got %d, want %d", f.Size, expected.Releases["2.31.0"][0].Size)
		}
	}
	if len(got.URLs) != len(expected.URLs) {
		t.Errorf("URLs length: got %d, want %d", len(got.URLs), len(expected.URLs))
	}
}

func TestValidateName(t *testing.T) {
	valid := []string{
		"requests",
		"flask-cors",
		"python_dateutil",
		"Jinja2",
		"A",         // single character
		"a1",        // alphanumeric
		"pkg.name",  // dot separator
	}
	for _, name := range valid {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q): expected nil error, got %v", name, err)
		}
	}

	invalid := []string{
		"",
		"../etc/passwd",
		"foo/bar",
		"foo bar",
		".hidden",
		"-leading-hyphen",
		"trailing-hyphen-",
		"foo\\bar",
		"foo..bar",
	}
	for _, name := range invalid {
		if err := ValidateName(name); err == nil {
			t.Errorf("ValidateName(%q): expected error, got nil", name)
		}
	}
}

func TestFetchPackageInvalidName(t *testing.T) {
	client := NewClient()
	got, err := client.FetchPackage(context.Background(), "../etc/passwd")
	if err == nil {
		t.Fatal("expected error for invalid package name, got nil")
	}
	if got != nil {
		t.Errorf("expected nil response on error, got %+v", got)
	}
}

func TestFetchPackageNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer server.Close()

	client := NewClient(WithBaseURL(server.URL))
	got, err := client.FetchPackage(context.Background(), "nonexistent-package-xyz")
	if err == nil {
		t.Fatal("expected error for 404 response, got nil")
	}
	if got != nil {
		t.Errorf("expected nil response on error, got %+v", got)
	}
}

func TestFetchPackageAtVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pypi/httpx/0.27.0/json" {
			http.Error(w, "wrong path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"info":{"name":"httpx","version":"0.27.0","requires_dist":["anyio","certifi"]},"urls":[],"releases":{}}`)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))

	resp, err := c.FetchPackageAtVersion(context.Background(), "httpx", "0.27.0")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp.Info.Version != "0.27.0" {
		t.Errorf("got version %q, want 0.27.0", resp.Info.Version)
	}
	if len(resp.Info.RequiresDist) != 2 {
		t.Errorf("expected 2 requires_dist, got %d", len(resp.Info.RequiresDist))
	}
}

func TestFetchPackageAtVersion_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	_, err := c.FetchPackageAtVersion(context.Background(), "httpx", "9.9.9")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestValidateVersion(t *testing.T) {
	valid := []string{
		"1.2.3",
		"0.28.1",
		"2.0.0rc1",
		"1.0.0.post1",
		"1!1.0",
		"1.0+local",
		"1.0.dev456",
		"2021.4",
		"1.0b2",
	}
	for _, version := range valid {
		if err := ValidateVersion(version); err != nil {
			t.Errorf("ValidateVersion(%q): expected nil error, got %v", version, err)
		}
	}

	invalid := []string{
		"",
		"../x",
		"a/b",
		"a b",
		"a?b",
		"a#b",
		"a%2fb",
		".1",
		"+1",
		strings.Repeat("1", 200),
	}
	for _, version := range invalid {
		if err := ValidateVersion(version); err == nil {
			t.Errorf("ValidateVersion(%q): expected error, got nil", version)
		}
	}
}

func TestFetchPackageAtVersion_InvalidVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called")
	}))
	defer srv.Close()

	c := NewClient(WithBaseURL(srv.URL))
	got, err := c.FetchPackageAtVersion(context.Background(), "httpx", "../json")
	if err == nil {
		t.Fatal("expected error for invalid version, got nil")
	}
	if got != nil {
		t.Errorf("expected nil response on error, got %+v", got)
	}
}

func TestPackageInfo_DropsUnsafeURLs(t *testing.T) {
	const body = `{"info":{
		"name":"x",
		"home_page":"java\tscript:alert(1)",
		"project_urls":{
			"Homepage":"https://example.com",
			"Docs":"mailto:docs@example.com",
			"Evil":"javascript:alert(1)",
			"Tab":"java\tscript:alert(1)",
			"Control":"\u0001javascript:alert(1)",
			"Data":"data:text/html,hi"
		}}}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	got, err := NewClient(WithBaseURL(srv.URL)).FetchPackage(context.Background(), "x")
	if err != nil {
		t.Fatalf("FetchPackage: %v", err)
	}
	if got.Info.HomePage != "" {
		t.Errorf("HomePage = %q, want empty", got.Info.HomePage)
	}
	if len(got.Info.ProjectURLs) != 2 ||
		got.Info.ProjectURLs["Homepage"] != "https://example.com" ||
		got.Info.ProjectURLs["Docs"] != "mailto:docs@example.com" {
		t.Errorf("ProjectURLs = %v", got.Info.ProjectURLs)
	}
}

func TestPackageInfo_KeepsSafeHomePageAndOtherFields(t *testing.T) {
	var got PackageInfo
	err := json.Unmarshal([]byte(`{"name":"x","version":"1","home_page":"https://example.com"}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "x" || got.Version != "1" || got.HomePage != "https://example.com" {
		t.Errorf("got %+v", got)
	}
	if got.ProjectURLs != nil {
		t.Errorf("ProjectURLs = %v, want nil", got.ProjectURLs)
	}
}

// PEP 592 yanks files; a release is yanked only when all of its files are.
func TestYankStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		files      []ReleaseFile
		wantYanked bool
		wantReason string
	}{
		{"no files", nil, false, ""},
		{"live", []ReleaseFile{{}, {}}, false, ""},
		{"all yanked, reason trimmed", []ReleaseFile{{Yanked: true, YankedReason: "Yanked due to conflicts with CVE-2024-35195 mitigation "}, {Yanked: true}}, true, "Yanked due to conflicts with CVE-2024-35195 mitigation"},
		{"reason from a later file", []ReleaseFile{{Yanked: true}, {Yanked: true, YankedReason: "bad build"}}, true, "bad build"},
		{"one live file", []ReleaseFile{{Yanked: true, YankedReason: "bad build"}, {}}, false, ""},
	} {
		yanked, reason := YankStatus(tc.files)
		if yanked != tc.wantYanked || reason != tc.wantReason {
			t.Errorf("%s: YankStatus = (%v, %q), want (%v, %q)", tc.name, yanked, reason, tc.wantYanked, tc.wantReason)
		}
	}
}

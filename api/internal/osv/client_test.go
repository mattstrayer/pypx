package osv_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/pypx/api/internal/osv"
)

// fixtureClient returns a client whose OSV answers with the saved
// api.osv.dev response in testdata/name.
func fixtureClient(t *testing.T, name string) *osv.Client {
	t.Helper()
	fixture, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(fixture)
	}))
	t.Cleanup(srv.Close)
	return osv.NewClient(osv.WithBaseURL(srv.URL))
}

// answerClient returns a client whose OSV answers with the given JSON body.
func answerClient(t *testing.T, body string) *osv.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return osv.NewClient(osv.WithBaseURL(srv.URL))
}

// Regression: osv.dev returns the GHSA and PYSEC record of one issue
// separately, and each lists the other under aliases. The page counted two.
func TestFetchVulnsMergesRecordsOfOneIssue(t *testing.T) {
	c := fixtureClient(t, "ecdsa-advisory.json")
	vulns, err := c.FetchVulns(context.Background(), "ecdsa", "0.19.2")
	if err != nil {
		t.Fatal(err)
	}
	if len(vulns) != 1 {
		t.Fatalf("got %d advisories for GHSA-wj6h-64fc-37mp + PYSEC-2026-1325, want 1", len(vulns))
	}
	v := vulns[0]
	if v.ID != "GHSA-wj6h-64fc-37mp" {
		t.Errorf("ID = %q, want the GHSA id", v.ID)
	}
	wantIDs := []string{"CVE-2024-23342", "GHSA-wj6h-64fc-37mp", "PYSEC-2026-1325"}
	if !reflect.DeepEqual(v.IDs, wantIDs) {
		t.Errorf("IDs = %v, want %v", v.IDs, wantIDs)
	}
	if v.Severity != "HIGH" {
		t.Errorf("severity = %q, want HIGH", v.Severity)
	}
	if v.AffectedRange != "all versions" || len(v.FixedIn) != 0 {
		t.Errorf("range = %q, fixed_in = %v; an unfixed advisory affects all versions with no fix", v.AffectedRange, v.FixedIn)
	}
}

// Two unrelated advisories must stay two, even when they share a package.
func TestFetchVulnsKeepsUnrelatedRecordsApart(t *testing.T) {
	c := answerClient(t, `{"vulns":[
		{"id":"GHSA-aaaa-aaaa-aaaa","aliases":["CVE-2026-0001"],"affected":[{"package":{"name":"requests","ecosystem":"PyPI"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"2.32.0"}]}]}]},
		{"id":"GHSA-bbbb-bbbb-bbbb","aliases":["CVE-2026-0002"],"affected":[{"package":{"name":"requests","ecosystem":"PyPI"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"2.31.0"}]}]}]}
	]}`)
	vulns, err := c.FetchVulns(context.Background(), "requests", "2.30.0")
	if err != nil {
		t.Fatal(err)
	}
	if len(vulns) != 2 {
		t.Fatalf("got %d advisories, want 2", len(vulns))
	}
}

// A GHSA record can list one alias that a second record also lists without
// the two ever naming each other; they are still one issue.
func TestFetchVulnsMergesThroughSharedAlias(t *testing.T) {
	c := answerClient(t, `{"vulns":[
		{"id":"GHSA-aaaa-aaaa-aaaa","aliases":["CVE-2026-0001"]},
		{"id":"PYSEC-2026-1","aliases":["CVE-2026-0001","GHSA-bbbb-bbbb-bbbb"]},
		{"id":"GHSA-bbbb-bbbb-bbbb","aliases":["PYSEC-2026-1"]}
	]}`)
	vulns, err := c.FetchVulns(context.Background(), "requests", "2.30.0")
	if err != nil {
		t.Fatal(err)
	}
	if len(vulns) != 1 {
		t.Fatalf("got %d advisories, want 1: %+v", len(vulns), vulns)
	}
	if len(vulns[0].IDs) != 4 {
		t.Errorf("IDs = %v, want all four ids kept", vulns[0].IDs)
	}
}

// A GitHub-reviewed PyPI advisory with one range, as osv.dev serves it.
func TestFetchVulnsSingleRange(t *testing.T) {
	c := answerClient(t, `{"vulns":[{
		"id":"GHSA-9wx4-h78v-vm56",
		"summary":"Requests session cookies can leak",
		"database_specific":{"severity":"MODERATE"},
		"affected":[{"package":{"name":"requests","ecosystem":"PyPI"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"2.32.0"}]}]}],
		"references":[{"url":"https://github.com/advisories/GHSA-9wx4-h78v-vm56"}]
	}]}`)
	vulns, err := c.FetchVulns(context.Background(), "requests", "2.31.0")
	if err != nil {
		t.Fatal(err)
	}
	if len(vulns) != 1 {
		t.Fatalf("expected 1 vuln, got %d", len(vulns))
	}
	v := vulns[0]
	if v.AffectedRange != "<2.32.0" {
		t.Errorf("AffectedRange = %q, want <2.32.0", v.AffectedRange)
	}
	if !reflect.DeepEqual(v.FixedIn, []string{"2.32.0"}) {
		t.Errorf("FixedIn = %v, want [2.32.0]", v.FixedIn)
	}
	if v.Severity != "MEDIUM" {
		t.Errorf("severity = %q, want MEDIUM (GitHub says MODERATE)", v.Severity)
	}
	if v.URL != "https://github.com/advisories/GHSA-9wx4-h78v-vm56" {
		t.Errorf("URL = %q, want the record's first reference", v.URL)
	}
}

// Regression: only the first affected entry and the last range event
// were read, so a Django 5.2 user was told PYSEC-2026-4035 (fixed in 5.2.17
// and 6.0.8) did not apply to them.
func TestFetchVulnsKeepsEverySpanAndFix(t *testing.T) {
	c := fixtureClient(t, "django-advisory.json")
	vulns, err := c.FetchVulns(context.Background(), "django", "5.2.16")
	if err != nil {
		t.Fatal(err)
	}
	if len(vulns) != 1 {
		t.Fatalf("got %d advisories, want 1", len(vulns))
	}
	if got, want := vulns[0].AffectedRange, "<5.2.17 || >=6.0a1, <6.0.8"; got != want {
		t.Errorf("AffectedRange = %q, want %q", got, want)
	}
	if got, want := vulns[0].FixedIn, []string{"5.2.17", "6.0.8"}; !reflect.DeepEqual(got, want) {
		t.Errorf("FixedIn = %v, want %v", got, want)
	}
	wantIDs := []string{"BIT-django-2026-15307", "CVE-2026-15307", "GHSA-wvqv-fj8w-qmhm", "PYSEC-2026-4035"}
	if !reflect.DeepEqual(vulns[0].IDs, wantIDs) {
		t.Errorf("IDs = %v, want %v", vulns[0].IDs, wantIDs)
	}
}

// Regression: severity was the raw CVSS vector (or "Unknown"), and
// summary.txt guessed a level from "/C:H" substrings that CVSS 4.0 vectors
// (VC/VI/VA) never contain, so a high-impact CVSS 4.0 advisory read LOW.
func TestFetchVulnsSeverityLevel(t *testing.T) {
	pkg := `"affected":[{"package":{"name":"x","ecosystem":"PyPI"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"}]}]}]`
	cases := []struct {
		name, record, want string
	}{
		{
			"GitHub label wins over the vectors",
			`{"id":"GHSA-a","database_specific":{"severity":"CRITICAL"},"severity":[{"type":"CVSS_V3","score":"CVSS:3.1/AV:N/AC:L/PR:L/UI:N/S:U/C:H/I:H/A:H"}],` + pkg + `}`,
			"CRITICAL",
		},
		{
			"CVSS 3.1 score 7.4 is HIGH",
			`{"id":"PYSEC-a","severity":[{"type":"CVSS_V3","score":"CVSS:3.1/AV:N/AC:H/PR:N/UI:N/S:U/C:H/I:H/A:N"}],` + pkg + `}`,
			"HIGH",
		},
		{
			"CVSS 4.0 with all three vulnerable-system impacts high is CRITICAL (9.3)",
			`{"id":"PYSEC-b","severity":[{"type":"CVSS_V4","score":"CVSS:4.0/AV:N/AC:L/AT:N/PR:N/UI:N/VC:H/VI:H/VA:H/SC:N/SI:N/SA:N"}],` + pkg + `}`,
			"CRITICAL",
		},
		{
			"CVSS 4.0 with only availability high is MEDIUM (5.7), not LOW",
			`{"id":"PYSEC-c","severity":[{"type":"CVSS_V4","score":"CVSS:4.0/AV:L/AC:H/AT:P/PR:N/UI:P/VC:N/VI:N/VA:H/SC:N/SI:N/SA:N"}],` + pkg + `}`,
			"MEDIUM",
		},
		{
			"CVSS 4.0 with low confidentiality impact only is LOW (2.3)",
			`{"id":"PYSEC-d","severity":[{"type":"CVSS_V4","score":"CVSS:4.0/AV:N/AC:L/AT:P/PR:N/UI:P/VC:L/VI:N/VA:N/SC:N/SI:N/SA:N/E:X/CR:X/IR:X/AR:X/MAV:X/MAC:X/MAT:X/MPR:X/MUI:X/MVC:X/MVI:X/MVA:X/MSC:X/MSI:X/MSA:X/S:X/AU:X/R:X/V:X/RE:X/U:X"}],` + pkg + `}`,
			"LOW",
		},
		{
			"no severity at all is Unknown",
			`{"id":"PYSEC-e",` + pkg + `}`,
			"Unknown",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := answerClient(t, `{"vulns":[`+tc.record+`]}`)
			vulns, err := c.FetchVulns(context.Background(), "x", "1.0")
			if err != nil {
				t.Fatal(err)
			}
			if len(vulns) != 1 {
				t.Fatalf("got %d advisories, want 1", len(vulns))
			}
			if vulns[0].Severity != tc.want {
				t.Errorf("severity = %q, want %q", vulns[0].Severity, tc.want)
			}
		})
	}
}

// One OSV record can cover several packages and ecosystems (a Debian entry,
// or a sibling PyPI package fixed in a different release). Only the queried
// PyPI package's ranges belong in its advisory.
func TestFetchVulnsIgnoresOtherPackagesRanges(t *testing.T) {
	c := answerClient(t, `{"vulns":[{
		"id":"GHSA-mixed",
		"affected":[
			{"package":{"name":"foo-bar","ecosystem":"Debian:12"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"9.9.9-1"}]}]},
			{"package":{"name":"foo-bar-extras","ecosystem":"PyPI"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"},{"fixed":"8.8.8"}]}]},
			{"package":{"name":"Foo_Bar","ecosystem":"PyPI"},"ranges":[
				{"type":"GIT","events":[{"introduced":"0"},{"fixed":"abc123"}]},
				{"type":"ECOSYSTEM","events":[{"introduced":"1.0"},{"fixed":"1.4"}]}
			]}
		]
	}]}`)
	vulns, err := c.FetchVulns(context.Background(), "foo-bar", "1.2")
	if err != nil {
		t.Fatal(err)
	}
	if got := vulns[0].AffectedRange; got != ">=1.0, <1.4" {
		t.Errorf("AffectedRange = %q, want >=1.0, <1.4", got)
	}
	if got := vulns[0].FixedIn; !reflect.DeepEqual(got, []string{"1.4"}) {
		t.Errorf("FixedIn = %v, want [1.4]", got)
	}
}

// The version the caller asks about must reach OSV, since without it OSV
// answers for every release ever published.
func TestFetchVulnsSendsVersion(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	c := osv.NewClient(osv.WithBaseURL(srv.URL))
	if _, err := c.FetchVulns(context.Background(), "django", "5.2.16"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotBody, `"version":"5.2.16"`) {
		t.Errorf("request body %s does not name the version", gotBody)
	}
}

func TestFetchVulnsNoVulns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/query" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	c := osv.NewClient(osv.WithBaseURL(srv.URL))
	vulns, err := c.FetchVulns(context.Background(), "safe-package", "")
	if err != nil {
		t.Fatalf("FetchVulns() error: %v", err)
	}
	if len(vulns) != 0 {
		t.Errorf("expected 0 vulns, got %d", len(vulns))
	}
}

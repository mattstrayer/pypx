package enrichment

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func TestParseDependencies(t *testing.T) {
	input := []string{
		`charset-normalizer (<4,>=2)`,
		`idna (<4,>=2.5)`,
		`urllib3 (<3,>=1.21.1)`,
		`certifi (>=2017.4.17)`,
		`PySocks (!=1.5.7,>=1.5.6) ; extra == "socks"`,
		`chardet (<6,>=3.0.2) ; extra == "security"`,
	}

	tree := ParseDependencies(input)

	if len(tree.Required) != 4 {
		t.Fatalf("expected 4 required deps, got %d", len(tree.Required))
	}

	if tree.Required[0].Name != "charset-normalizer" {
		t.Errorf("expected first dep name 'charset-normalizer', got %q", tree.Required[0].Name)
	}
	if tree.Required[0].Constraint != "<4,>=2" {
		t.Errorf("expected first dep constraint '<4,>=2', got %q", tree.Required[0].Constraint)
	}

	if len(tree.Extras) != 2 {
		t.Fatalf("expected 2 extras groups, got %d", len(tree.Extras))
	}

	socks, ok := tree.Extras["socks"]
	if !ok {
		t.Fatal("expected 'socks' extras group")
	}
	if len(socks) != 1 {
		t.Fatalf("expected 1 dep in socks group, got %d", len(socks))
	}
	if socks[0].Name != "PySocks" {
		t.Errorf("expected socks dep name 'PySocks', got %q", socks[0].Name)
	}

	if _, ok := tree.Extras["security"]; !ok {
		t.Fatal("expected 'security' extras group")
	}
}

func TestParseDependenciesEmpty(t *testing.T) {
	tree := ParseDependencies(nil)

	if len(tree.Required) != 0 {
		t.Errorf("expected 0 required deps, got %d", len(tree.Required))
	}
	if len(tree.Extras) != 0 {
		t.Errorf("expected 0 extras groups, got %d", len(tree.Extras))
	}
	if tree.Required == nil {
		t.Error("Required slice should not be nil")
	}
	if tree.Extras == nil {
		t.Error("Extras map should not be nil")
	}
}

func TestParseSingleDep(t *testing.T) {
	tree := ParseDependencies([]string{"click (>=7.0)"})

	if len(tree.Required) != 1 {
		t.Fatalf("expected 1 required dep, got %d", len(tree.Required))
	}
	if tree.Required[0].Name != "click" {
		t.Errorf("expected dep name 'click', got %q", tree.Required[0].Name)
	}
}

// TestParseDepsInlineConstraint covers the inline PEP 508 form (no parentheses),
// e.g. "botocore<1.43.0,>=1.42.88" — these are characterization tests that pin
// current parser behavior. Cases marked SUSPECT flag behavior that may be a bug.
func TestParseDepsInlineConstraint(t *testing.T) {
	cases := []struct {
		input      string
		wantName   string
		wantConstr string
		suspect    string // non-empty if behavior looks questionable
	}{
		{
			input:      "botocore<1.43.0,>=1.42.88",
			wantName:   "botocore",
			wantConstr: "<1.43.0,>=1.42.88",
		},
		{
			input:      "requests>=2.0",
			wantName:   "requests",
			wantConstr: ">=2.0",
		},
		{
			input:      "urllib3~=2.0",
			wantName:   "urllib3",
			wantConstr: "~=2.0",
		},
		{
			input:      "packaging!=22.0",
			wantName:   "packaging",
			wantConstr: "!=22.0",
		},
		{
			input:      "flask",
			wantName:   "flask",
			wantConstr: "",
		},
		{
			// Space before operator — TrimSpace on name side should handle this.
			input:      "requests >=2.0",
			wantName:   "requests",
			wantConstr: ">=2.0",
		},
		{
			// Extras bracket is stripped from the name per PEP 508.
			input:      "requests[socks]>=1.5",
			wantName:   "requests",
			wantConstr: ">=1.5",
		},
		{
			input:      "celery[redis]>=5.0",
			wantName:   "celery",
			wantConstr: ">=5.0",
		},
		{
			input:      "celery[redis,auth] (>=5.0)",
			wantName:   "celery",
			wantConstr: ">=5.0",
		},
		{
			input:      "pkg @ https://example.com/pkg-1.0.tar.gz",
			wantName:   "pkg",
			wantConstr: "https://example.com/pkg-1.0.tar.gz",
		},
	}

	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			dep := parseDep(tc.input)
			if dep.Name != tc.wantName {
				t.Errorf("Name: got %q, want %q", dep.Name, tc.wantName)
			}
			if dep.Constraint != tc.wantConstr {
				t.Errorf("Constraint: got %q, want %q", dep.Constraint, tc.wantConstr)
			}
			if tc.suspect != "" {
				t.Logf("SUSPECT (characterization): %s", tc.suspect)
			}
		})
	}
}

// TestParseDependenciesInlineWithMarker verifies that an inline-constraint dep with
// a non-extras marker (python_version) is routed to Required, not Extras, and that
// the marker is stripped from the constraint before storage.
func TestParseDependenciesInlineWithMarker(t *testing.T) {
	input := []string{`idna>=2.5 ; python_version < "3.9"`}
	tree := ParseDependencies(input)

	if len(tree.Required) != 1 {
		t.Fatalf("expected 1 required dep, got %d", len(tree.Required))
	}
	dep := tree.Required[0]
	if dep.Name != "idna" {
		t.Errorf("Name: got %q, want %q", dep.Name, "idna")
	}
	if dep.Constraint != ">=2.5" {
		t.Errorf("Constraint: got %q, want %q", dep.Constraint, ">=2.5")
	}
	if len(tree.Extras) != 0 {
		t.Errorf("expected 0 extras groups, got %d", len(tree.Extras))
	}
}

type requiresDistFixture struct {
	Version      string   `json:"version"`
	RequiresDist []string `json:"requires_dist"`
}

// loadRequiresDist reads requires_dist lists saved from PyPI's JSON API
// (requests 2.31.0 and 2.32.3, tqdm, pandas, cryptography).
func loadRequiresDist(t *testing.T, key string) []string {
	t.Helper()
	raw, err := os.ReadFile("testdata/requires_dist.json")
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]requiresDistFixture
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	f, ok := all[key]
	if !ok {
		t.Fatalf("fixture %q missing", key)
	}
	return f.RequiresDist
}

func depNames(deps []Dependency) []string {
	out := make([]string, len(deps))
	for i, d := range deps {
		out[i] = d.Name
	}
	return out
}

// PYPX-18 audit, P12: requests 2.31.0 writes its extras with single quotes,
// which the old double-quote regex missed, so PySocks and chardet showed as
// required.
func TestParseDependencies_SingleQuotedExtrasAndPEP685Names(t *testing.T) {
	tree := ParseDependencies(loadRequiresDist(t, "requests-2.31.0"))

	if got, want := depNames(tree.Required), []string{"charset-normalizer", "idna", "urllib3", "certifi"}; !reflect.DeepEqual(got, want) {
		t.Errorf("required = %v, want %v", got, want)
	}
	if got := depNames(tree.Extras["socks"]); !reflect.DeepEqual(got, []string{"PySocks"}) {
		t.Errorf("socks extra = %v, want [PySocks]", got)
	}
	// 2.31.0 spells the extra use_chardet_on_py3, 2.32.3 use-chardet-on-py3:
	// PEP 685 makes them one name.
	if got := depNames(tree.Extras["use-chardet-on-py3"]); !reflect.DeepEqual(got, []string{"chardet"}) {
		t.Errorf("use-chardet-on-py3 extra = %v, want [chardet]", got)
	}
	if _, ok := tree.Extras["use_chardet_on_py3"]; ok {
		t.Error("extra name was not normalized: use_chardet_on_py3 present")
	}

	newer := ParseDependencies(loadRequiresDist(t, "requests-2.32.3"))
	if !reflect.DeepEqual(depNames(newer.Required), depNames(tree.Required)) {
		t.Errorf("2.32.3 required %v differs from 2.31.0 required %v", depNames(newer.Required), depNames(tree.Required))
	}
}

// PYPX-18 audit, P12: pandas listed numpy and tzdata twice and tqdm showed
// colorama as required everywhere, with no hint that each is conditional.
func TestParseDependencies_KeepsEnvironmentMarkers(t *testing.T) {
	pandas := ParseDependencies(loadRequiresDist(t, "pandas"))
	want := []Dependency{
		{Name: "numpy", Constraint: ">=2.0.2", Marker: `python_version < "3.14"`},
		{Name: "numpy", Constraint: ">=2.3.3", Marker: `python_version >= "3.14"`},
		{Name: "python-dateutil", Constraint: ">=2.9.0"},
		{Name: "tzdata", Marker: `sys_platform == "win32"`},
		{Name: "tzdata", Marker: `sys_platform == "emscripten"`},
	}
	if !reflect.DeepEqual(pandas.Required, want) {
		t.Errorf("pandas required =\n %+v\nwant\n %+v", pandas.Required, want)
	}
	if got := pandas.RequiredCount(); got != 3 {
		t.Errorf("pandas RequiredCount = %d, want 3 (numpy, python-dateutil, tzdata)", got)
	}

	tqdm := ParseDependencies(loadRequiresDist(t, "tqdm"))
	if !reflect.DeepEqual(tqdm.Required, []Dependency{{Name: "colorama", Marker: `platform_system == "Windows"`}}) {
		t.Errorf("tqdm required = %+v", tqdm.Required)
	}

	crypto := ParseDependencies(loadRequiresDist(t, "cryptography"))
	if got := crypto.Required[2]; got != (Dependency{Name: "typing-extensions", Constraint: ">=4.13.2", Marker: `python_full_version < "3.11"`}) {
		t.Errorf("cryptography typing-extensions = %+v", got)
	}
	if got := crypto.Required[1].Marker; got != `python_full_version >= "3.15" and platform_python_implementation != "PyPy"` {
		t.Errorf("cryptography second cffi marker = %q", got)
	}
}

// PYPX-18 audit, P12: setuptools-built metadata writes several extras as one
// or-joined marker and may combine an extra with an environment marker.
func TestParseDependencies_ExtraMarkerForms(t *testing.T) {
	cases := []struct {
		name        string
		requirement string
		wantExtras  map[string]string // extra -> marker kept on the dependency
		wantMarker  string            // marker when the dependency stays required
	}{
		{"or-joined extras", `foo>=1; extra == "a" or extra == "b"`, map[string]string{"a": "", "b": ""}, ""},
		{"or-joined, mixed quotes", `foo; extra == 'a' or extra == "Dev_Tools"`, map[string]string{"a": "", "dev-tools": ""}, ""},
		{"marker then extra", `foo; (python_version < "3.8") and extra == 'testing'`, map[string]string{"testing": `python_version < "3.8"`}, ""},
		{"extra then marker", `foo; extra == "win" and sys_platform == "win32"`, map[string]string{"win": `sys_platform == "win32"`}, ""},
		{"grouped extras and marker", `foo; (extra == "a" or extra == "b") and python_version >= "3.10"`, map[string]string{"a": `python_version >= "3.10"`, "b": `python_version >= "3.10"`}, ""},
		{"reversed comparison", `foo; "socks" == extra`, map[string]string{"socks": ""}, ""},
		{"extra or environment keeps it required", `foo; extra == "a" or sys_platform == "win32"`, nil, `extra == "a" or sys_platform == "win32"`},
		{"environment only", `foo; python_version<'3.9' and os_name=="nt"`, nil, `python_version < "3.9" and os_name == "nt"`},
		{"unparseable marker kept verbatim", `foo; python_version <`, nil, `python_version <`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := ParseDependencies([]string{tc.requirement})
			if tc.wantExtras == nil {
				if len(tree.Extras) != 0 || len(tree.Required) != 1 || tree.Required[0].Marker != tc.wantMarker {
					t.Fatalf("got required %+v extras %+v, want one required dep with marker %q", tree.Required, tree.Extras, tc.wantMarker)
				}
				return
			}
			if len(tree.Required) != 0 {
				t.Errorf("required = %+v, want none", tree.Required)
			}
			got := map[string]string{}
			for extra, deps := range tree.Extras {
				if len(deps) != 1 || deps[0].Name != "foo" {
					t.Errorf("extra %q deps = %+v", extra, deps)
					continue
				}
				got[extra] = deps[0].Marker
			}
			if !reflect.DeepEqual(got, tc.wantExtras) {
				t.Errorf("extras = %v, want %v", got, tc.wantExtras)
			}
		})
	}
}

func TestNormalizeName(t *testing.T) {
	for in, want := range map[string]string{
		"use_chardet_on_py3": "use-chardet-on-py3",
		"Dev.Tools":          "dev-tools",
		"a__b--c..d":         "a-b-c-d",
		"PySocks":            "pysocks",
	} {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

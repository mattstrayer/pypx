package textfmt_test

import (
	"strings"
	"testing"

	"github.com/pypx/api/internal/enrichment"
	"github.com/pypx/api/internal/textfmt"
)

// PYPX-18 audit, P12: package.txt and summary.txt must show the marker that
// gates a requirement, or pandas looks like it needs two numpy and two tzdata.
func TestFormatDependencyAndTextOutputsKeepMarkers(t *testing.T) {
	tzdata := enrichment.Dependency{Name: "tzdata", Marker: `sys_platform == "win32"`}
	numpy := enrichment.Dependency{Name: "numpy", Constraint: ">=2.0.2", Marker: `python_version < "3.14"`}
	plain := enrichment.Dependency{Name: "python-dateutil", Constraint: ">=2.9.0"}

	for _, tc := range []struct {
		dep  enrichment.Dependency
		want string
	}{
		{tzdata, `tzdata ; sys_platform == "win32"`},
		{numpy, `numpy >=2.0.2 ; python_version < "3.14"`},
		{plain, `python-dateutil >=2.9.0`},
		{enrichment.Dependency{Name: "tzdata"}, `tzdata`},
	} {
		if got := textfmt.FormatDependency(tc.dep); got != tc.want {
			t.Errorf("FormatDependency(%+v) = %q, want %q", tc.dep, got, tc.want)
		}
	}

	p := fixturePackage()
	p.Dependencies = enrichment.DependencyTree{
		Required: []enrichment.Dependency{numpy, plain, tzdata},
		Extras:   map[string][]enrichment.Dependency{"win": {{Name: "colorama", Marker: `platform_system == "Windows"`}}},
	}
	for name, out := range map[string]string{
		"package": textfmt.FormatPackage(p),
		"summary": textfmt.FormatSummary(&textfmt.SummaryInput{Package: p}),
	} {
		for _, want := range []string{`numpy >=2.0.2 ; python_version < "3.14"`, `tzdata ; sys_platform == "win32"`} {
			if !strings.Contains(out, want) {
				t.Errorf("%s output missing %q:\n%s", name, want, out)
			}
		}
	}
	if out := textfmt.FormatPackage(p); !strings.Contains(out, `colorama ; platform_system == "Windows"`) {
		t.Errorf("package output missing extra marker:\n%s", out)
	}
}

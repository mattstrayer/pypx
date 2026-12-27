package enrichment_test

import (
	"testing"

	"github.com/pypx/api/internal/enrichment"
)

// FuzzParseDependencies feeds ParseDependencies the requires_dist of any PyPI
// package. It must not panic, and it keeps its documented promise that the
// required list and the extras map are never nil. The nightly fuzz workflow
// runs it.
func FuzzParseDependencies(f *testing.F) {
	for _, seed := range []string{
		"requests>=2.0",
		`foo[bar]; extra == "x"`,
		`a (>=1.0) ; python_version < "3"`,
		`pytest>=7 ; extra == "test" and python_version >= "3.8"`,
		"name @ https://example.com/name.whl",
		"[", "x;", "x[", "x (", "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		tree := enrichment.ParseDependencies([]string{line, line})
		if tree.Required == nil || tree.Extras == nil {
			t.Fatalf("ParseDependencies(%q) returned a nil list or map: %+v", line, tree)
		}
	})
}

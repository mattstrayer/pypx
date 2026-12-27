package changelog_test

import (
	"testing"

	"github.com/pypx/api/internal/changelog"
)

// FuzzParse feeds Parse a CHANGELOG file from any repository a package links
// to. It must not panic, and it keeps its documented strict mode: no entries
// unless the file has at least two version sections. The nightly fuzz workflow
// runs it.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		"## [1.1.0] - 2024-02-01\n- added\n\n## [1.0.0] - 2024-01-01\n- first\n",
		"## [v1.17.0](https://example.com) (2026-03-13)\n- a\n\n## [v1.16.0](https://example.com) (2026-02-13)\n- b\n",
		"## 2.31.0 (2026-04-08)\n- a\n\n## 2.30.0 (2026-03-08)\n- b\n",
		"1.1.0\n=====\n\nReleased 2024-02-01\n\n- a\n\n1.0.0\n=====\n\n- b\n",
		"Version 2.0\n-----------\n- a\n\nVersion 1.0\n-----------\n- b\n",
		"## Unreleased\n- wip\n\n## 1.0.0\n- a\n",
		"## [1.0]\n",
		"v2\n--\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, content string) {
		entries := changelog.Parse(content)
		if len(entries) == 1 {
			t.Fatalf("Parse(%q) returned one entry, want none or at least two", content)
		}
	})
}

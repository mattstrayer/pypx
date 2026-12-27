package markdown_test

import (
	"strings"
	"testing"

	"github.com/pypx/api/internal/markdown"
)

// FuzzRenderSafe feeds RenderSafe the untrusted description or changelog text
// of any PyPI package. It must not panic, and raw HTML in the source must not
// reach the output as a script tag. The nightly fuzz workflow runs it.
func FuzzRenderSafe(f *testing.F) {
	for _, seed := range []string{
		"# Title\n\nBody with **bold**, _italic_ and `code`.\n",
		"```python\nprint(1)\n```\n",
		"| a | b |\n|---|---|\n| 1 | 2 |\n",
		"[link](https://example.com) ![img](https://example.com/a.png)\n",
		"[x](javascript:alert(1)) <https://example.com>\n",
		"<script>alert(1)</script>\n",
		"- [ ] task\n- [x] done\n\n~~strike~~\n",
		"> quote\n>\n> > nested\n",
		"* a\n  * b\n    * c\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		out, err := markdown.RenderSafe(src)
		if err != nil {
			t.Fatalf("RenderSafe error: %v", err)
		}
		if strings.Contains(strings.ToLower(out), "<script") {
			t.Fatalf("RenderSafe(%q) let a script tag through: %q", src, out)
		}
	})
}

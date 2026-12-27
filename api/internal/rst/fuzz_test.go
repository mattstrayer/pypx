package rst_test

import (
	"strings"
	"testing"

	"github.com/pypx/api/internal/rst"
)

// FuzzRender feeds Render the untrusted description of any PyPI package. It
// must not panic, and raw markup in the source must come out escaped. The
// nightly fuzz workflow runs it; `go test` replays the seeds below and the
// crashers kept under testdata/fuzz/FuzzRender.
func FuzzRender(f *testing.F) {
	for _, seed := range []string{
		"0\n\f", // crashed the API: an all-whitespace underline
		"Title\n=====\n\nBody with **bold**, *italic* and ``code``.\n",
		"Example::\n\n    code\n\n    more\n\nafter\n",
		".. code-block:: python\n\n    print(1)\n",
		".. |logo| image:: https://example.com/a.png\n    :target: https://example.com\n\n|logo| text\n",
		"`link <https://example.com>`_ and :ref:`role`\n",
		"- one\n- two\n\nplain\n",
		"A\r\n=\r\n\r\nB\r\n",
		".. note::\n\n    <script>alert(1)</script>\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		out, err := rst.Render(src)
		if err != nil {
			t.Fatalf("Render error: %v", err)
		}
		if strings.Contains(strings.ToLower(out), "<script") {
			t.Fatalf("Render(%q) let a script tag through: %q", src, out)
		}
	})
}

package docstring

import (
	"regexp"
	"testing"

	"github.com/pypx/goopy/model"
)

func TestDetectGoogle(t *testing.T) {
	raw := "Short summary.\n\nArgs:\n    x: Description.\n"
	if got := Detect(raw); got != model.DocstringGoogle {
		t.Errorf("Detect() = %q, want %q", got, model.DocstringGoogle)
	}
}

func TestDetectNumPy(t *testing.T) {
	raw := "Short summary.\n\nParameters\n----------\nx : int\n    Description.\n"
	if got := Detect(raw); got != model.DocstringNumpy {
		t.Errorf("Detect() = %q, want %q", got, model.DocstringNumpy)
	}
}

func TestDetectSphinx(t *testing.T) {
	raw := "Short summary.\n\n:param x: Description.\n:type x: int\n"
	if got := Detect(raw); got != model.DocstringSphinx {
		t.Errorf("Detect() = %q, want %q", got, model.DocstringSphinx)
	}
}

func TestDetectPlain(t *testing.T) {
	raw := "Just a simple description."
	if got := Detect(raw); got != model.DocstringPlain {
		t.Errorf("Detect() = %q, want %q", got, model.DocstringPlain)
	}
}

func TestParsePlain(t *testing.T) {
	raw := "Short summary.\n\nExtended description\nspanning two lines."
	doc := Parse(raw)
	if doc.Text != "Short summary.\n\nExtended description\nspanning two lines." {
		t.Errorf("Text = %q", doc.Text)
	}
	if doc.Style != model.DocstringPlain {
		t.Errorf("Style = %q, want %q", doc.Style, model.DocstringPlain)
	}
}

func TestParseSummaryOnly(t *testing.T) {
	raw := "Just a summary."
	doc := Parse(raw)
	if doc.Text != "Just a summary." {
		t.Errorf("Text = %q", doc.Text)
	}
	if len(doc.Params) != 0 {
		t.Errorf("Params should be empty, got %d", len(doc.Params))
	}
}

// TestContainsGoogleSectionsFalsePositive verifies that "Args:" appearing
// mid-sentence does not trigger Google-style detection.
func TestContainsGoogleSectionsFalsePositive(t *testing.T) {
	raw := "Call f(Args=1) to configure the thing."
	if containsGoogleSections(raw) {
		t.Errorf("containsGoogleSections() = true for mid-sentence Args=1, want false")
	}
}

// TestContainsGoogleSectionsProperHeader verifies that a proper Google-style
// section header on its own line is correctly detected.
func TestContainsGoogleSectionsProperHeader(t *testing.T) {
	raw := "Short summary.\n\nArgs:\n    x: description"
	if !containsGoogleSections(raw) {
		t.Errorf("containsGoogleSections() = false for proper Google docstring, want true")
	}
}

func TestDetectMarkdownTableIsPlain(t *testing.T) {
	raw := "Options\n\nName\n----\nvalue\n\n| a | b |\n---------\n"
	if got := Detect(raw); got != model.DocstringPlain {
		t.Errorf("Detect() = %q, want %q", got, model.DocstringPlain)
	}
}

func TestParseGoogleYields(t *testing.T) {
	doc := Parse("Gen.\n\nYields:\n    int: The next value.\n")
	if doc.Yields == nil || doc.Yields.Type != "int" || doc.Yields.Description != "The next value." {
		t.Errorf("Yields = %+v", doc.Yields)
	}
}

func TestParseNumpyYields(t *testing.T) {
	doc := Parse("Gen.\n\nYields\n------\nint\n    The next value.\n")
	if doc.Style != model.DocstringNumpy {
		t.Fatalf("Style = %q", doc.Style)
	}
	if doc.Yields == nil || doc.Yields.Type != "int" || doc.Yields.Description != "The next value." {
		t.Errorf("Yields = %+v", doc.Yields)
	}
}

func TestParseSphinxRoleKeptInProse(t *testing.T) {
	doc := Parse("See :class:`Foo` for details.\n\n:param x: input")
	if doc.Style != model.DocstringSphinx {
		t.Fatalf("Style = %q", doc.Style)
	}
}

// googleSectionRegexp is the matcher containsGoogleSections replaced. It is the
// oracle for the scan that took its place: the output of Detect must not change.
var googleSectionRegexp = regexp.MustCompile(
	`(?m)^\s*(Args|Arguments|Returns|Return|Raises|Yields|Yield|Examples|Example|Note|Notes|Attributes|Todo|References|Parameters|Params):\s*$`,
)

var googleSectionCases = []string{
	"",
	"Args:",
	"Args:\n",
	"Short summary.\n\nArgs:\n    x: description",
	"Summary.\n\n\n   Returns:   \n   int",
	"Summary.\r\n\r\nArgs:\r\n  x: y\r\n",
	"Summary.\n\tRaises:\t\n",
	"Summary.\n\fNote:\f\nbody",
	"Summary.\n\vNote:\nbody",
	"Summary.\n\u00a0Note:\nbody",
	"Summary.\nNote:\u00a0\nbody",
	"Summary.\nArgs: x\n",
	"Summary.\nSee Args:\n",
	"Call f(Args=1) to configure the thing.",
	"args:\nbody",
	"ARGS:\nbody",
	"Args :\nbody",
	"Args::\nbody",
	"Argsx:\nbody",
	"xArgs:\nbody",
	"Summary.\nArgs:\x00\n",
	"Summary.\nReferences:",
	"Summary.\nTodo:\n\n",
	"Parameters:\n  a: b",
	"Params:",
	"Example:\n    >>> f()\nExamples:\n",
	"Summary\n   \n   \nYield:\n",
	"Summary\n\n:\n",
	"Notes:\r",
	"\rNotes:",
	"a\rNotes:\nb",
	"a\nNotes:\rb",
	"Raises:\n\n\n",
	"Raise:\nbody",
}

// TestContainsGoogleSectionsMatchesRegexp checks that the line scan accepts exactly
// what the regular expression it replaced accepted.
func TestContainsGoogleSectionsMatchesRegexp(t *testing.T) {
	for _, raw := range googleSectionCases {
		if got, want := containsGoogleSections(raw), googleSectionRegexp.MatchString(raw); got != want {
			t.Errorf("containsGoogleSections(%q) = %t, regexp says %t", raw, got, want)
		}
	}
}

func FuzzContainsGoogleSections(f *testing.F) {
	for _, raw := range googleSectionCases {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if got, want := containsGoogleSections(raw), googleSectionRegexp.MatchString(raw); got != want {
			t.Fatalf("containsGoogleSections(%q) = %t, regexp says %t", raw, got, want)
		}
	})
}

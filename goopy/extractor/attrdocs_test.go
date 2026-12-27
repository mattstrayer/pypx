package extractor

import (
	"testing"

	"github.com/pypx/goopy/model"
)

func attrDocText(a *model.Attribute) string {
	if a == nil || a.Docstring == nil {
		return ""
	}
	return a.Docstring.Text
}

// Source: pypx audit. pydantic.ConfigDict documents every key with a string
// after the field, rich and click do the same for module constants. Griffe,
// Sphinx autodoc and pdoc read these strings.
func TestAttributeDocstrings(t *testing.T) {
	m := extract(`
VERSION = "1.0"
"""The library version."""

DEFAULT_TIMEOUT: float = 5.0
"""Seconds to wait before giving up."""

UNDOCUMENTED = 1

class Config:
    title: str
    """The title of the model."""

    size: int = 3
    """The size, in bytes."""

    mode = "fast"
    '''How fast to run.'''

    plain = 1

    def __init__(self, name):
        self.name = name
        """The name of the instance."""
        self.kind: str = "x"
        """The kind."""
        self.bare = 1
`)
	moduleDocs := map[string]string{}
	for _, a := range m.Attributes {
		moduleDocs[a.Name] = attrDocText(a)
	}
	for name, want := range map[string]string{
		"VERSION":         "The library version.",
		"DEFAULT_TIMEOUT": "Seconds to wait before giving up.",
		"UNDOCUMENTED":    "",
	} {
		if got, ok := moduleDocs[name]; !ok || got != want {
			t.Errorf("module attribute %s docstring = %q (found %v), want %q", name, got, ok, want)
		}
	}

	classDocs := map[string]string{}
	for _, a := range m.Classes[0].Attributes {
		classDocs[a.Name] = attrDocText(a)
	}
	for name, want := range map[string]string{
		"title": "The title of the model.",
		"size":  "The size, in bytes.",
		"mode":  "How fast to run.",
		"plain": "",
		"name":  "The name of the instance.",
		"kind":  "The kind.",
		"bare":  "",
	} {
		if got, ok := classDocs[name]; !ok || got != want {
			t.Errorf("class attribute %s docstring = %q (found %v), want %q", name, got, ok, want)
		}
	}
}

func TestAttributeDocstringNeedsDirectlyFollowingString(t *testing.T) {
	m := extract(`
A = 1
print("not a docstring")
"""Stray string after other code."""

B = C = 2
"""Two targets are not one attribute's docstring."""

D, E = 1, 2
"""Tuple targets are not one attribute either."""
`)
	for _, a := range m.Attributes {
		if a.Docstring != nil {
			t.Errorf("attribute %s has docstring %q", a.Name, a.Docstring.Text)
		}
	}
}

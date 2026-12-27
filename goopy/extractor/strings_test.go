package extractor

import "testing"

// Source: pypx audit. numpy and pandas docstrings with "\\" and "\n" escapes, and
// latin-1 files with a coding line, showed raw escapes or U+FFFD on pypx.app.
func TestDocstringEscapesAreDecoded(t *testing.T) {
	m := extract(`def f():
    """Escape: \\ and \x41 here.\u00e9"""
`)
	if got, want := m.Functions[0].Docstring.Text, "Escape: \\ and A here.é"; got != want {
		t.Errorf("docstring = %q, want %q", got, want)
	}
}

func TestExportNamesAreDecoded(t *testing.T) {
	m := extract("__all__ = [\"caf\\xe9\"]\ndef caf\u00e9(): pass\n")
	if len(m.Functions) != 1 || m.Functions[0].Name != "café" {
		t.Errorf("functions = %+v, want the exported café", m.Functions)
	}
}

// Source: a file with "# -*- coding: latin-1 -*-" gave "Caf\ufffd." where CPython
// gives "Café.".
func TestLatin1SourceIsDecoded(t *testing.T) {
	m := extract("# -*- coding: latin-1 -*-\ndef f():\n    \"\"\"Caf\xe9.\"\"\"\n")
	if got, want := m.Functions[0].Docstring.Text, "Café."; got != want {
		t.Errorf("docstring = %q, want %q", got, want)
	}
}

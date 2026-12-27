// Package docstring detects and parses Python docstrings in Google, NumPy,
// Sphinx/reST, and plain styles into structured documentation.
package docstring

import (
	"strings"

	"github.com/pypx/goopy/model"
)

// Detect identifies the docstring style from raw text.
func Detect(raw string) model.DocstringStyle {
	if containsSphinxFields(raw) {
		return model.DocstringSphinx
	}
	if containsNumpySections(raw) {
		return model.DocstringNumpy
	}
	if containsGoogleSections(raw) {
		return model.DocstringGoogle
	}
	return model.DocstringPlain
}

// Parse detects the style and dispatches to the appropriate parser.
func Parse(raw string) *model.Docstring {
	raw = cleandoc(raw)
	style := Detect(raw)
	switch style {
	case model.DocstringGoogle:
		return parseGoogle(raw)
	case model.DocstringNumpy:
		return parseNumPy(raw)
	case model.DocstringSphinx:
		return parseSphinx(raw)
	default:
		return parsePlain(raw)
	}
}

func parsePlain(raw string) *model.Docstring {
	return &model.Docstring{
		Text:  strings.TrimSpace(raw),
		Style: model.DocstringPlain,
	}
}

func containsSphinxFields(raw string) bool {
	for _, field := range []string{"param", "parameter", "arg", "argument", "key", "keyword", "kwarg", "type"} {
		if strings.Contains(raw, ":"+field+" ") {
			return true
		}
	}
	return strings.Contains(raw, ":return:") || strings.Contains(raw, ":returns:") ||
		strings.Contains(raw, ":rtype:") || strings.Contains(raw, ":raises") || strings.Contains(raw, ":raise")
}

func containsNumpySections(raw string) bool {
	lines := strings.Split(raw, "\n")
	for i := 0; i < len(lines)-1; i++ {
		trimmed := strings.TrimSpace(lines[i])
		nextTrimmed := strings.TrimSpace(lines[i+1])
		if numpySectionNames[strings.ToLower(trimmed)] && len(nextTrimmed) >= 3 && allDashes(nextTrimmed) {
			return true
		}
	}
	return false
}

// numpySectionNames lists the section names NumPy-style detection accepts,
// lowercased. A dashed line under any other text is a markdown rule or table.
var numpySectionNames = map[string]bool{
	"parameters": true, "params": true, "other parameters": true,
	"returns": true, "return": true, "yields": true, "yield": true,
	"receives": true, "raises": true, "raise": true, "warns": true,
	"warnings": true, "see also": true, "notes": true, "references": true,
	"examples": true, "attributes": true, "methods": true,
}

// containsGoogleSections reports whether a line holds only a Google-style section
// header such as "Args:". Surrounding space is limited to spaces, tabs, form feeds
// and carriage returns, as the regular expression (?m)^\s*Name:\s*$ read it: RE2's
// \s has no vertical tab or Unicode space. A line scan with one map lookup per line
// costs a fraction of that expression, which took most of Parse's time on
// docstring-heavy packages.
func containsGoogleSections(raw string) bool {
	if !strings.Contains(raw, ":") {
		return false
	}
	for line := range strings.Lines(raw) {
		if googleHeaderSet[strings.Trim(line, " \t\f\r\n")] {
			return true
		}
	}
	return false
}

func allDashes(s string) bool {
	for _, c := range s {
		if c != '-' {
			return false
		}
	}
	return true
}

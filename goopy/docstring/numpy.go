package docstring

import (
	"strings"
	"unicode"

	"github.com/pypx/goopy/model"
)

// parseNumPy parses a NumPy-style docstring.
//
// NumPy sections are delimited by a header line followed by a line of dashes.
// Parameters and Other Parameters: "name : type" header, indented description lines.
// Returns and Yields: "name : type" or "type" entries → single *DocReturn.
// Raises: exception type on first line, indented description lines → []*DocRaises.
func parseNumPy(raw string) *model.Docstring {
	doc := &model.Docstring{
		Text:  raw,
		Style: model.DocstringNumpy,
	}

	lines := strings.Split(raw, "\n")
	sections := splitNumpySections(lines)

	// Section order must not depend on map iteration: Other Parameters follow
	// Parameters in doc.Params.
	var other []*model.DocParam
	for name, body := range sections {
		normalized := strings.ToLower(strings.TrimSpace(name))
		switch normalized {
		case "parameters", "params":
			doc.Params = parseNumpyParams(body)
		case "other parameters":
			other = parseNumpyParams(body)
		case "returns", "return":
			doc.Returns = parseNumpyReturn(body)
		case "yields", "yield":
			doc.Yields = parseNumpyReturn(body)
		case "raises", "raise":
			doc.Raises = parseNumpyRaises(body)
		}
	}
	doc.Params = append(doc.Params, other...)

	return doc
}

// splitNumpySections finds all NumPy-style section headers (header + dashes)
// and returns a map of section name → lines of body content.
func splitNumpySections(lines []string) map[string][]string {
	result := make(map[string][]string)

	i := 0
	for i < len(lines) {
		// A section header is a non-empty line whose next non-empty sibling is all dashes.
		if i+1 < len(lines) {
			header := strings.TrimSpace(lines[i])
			dashes := strings.TrimSpace(lines[i+1])
			if header != "" && len(dashes) >= 3 && allDashes(dashes) {
				sectionName := header
				i += 2 // skip header and dashes line

				// Collect body lines until the next section header.
				var body []string
				for i < len(lines) {
					// Peek ahead: is this the start of a new section?
					if i+1 < len(lines) {
						nextHeader := strings.TrimSpace(lines[i])
						nextDashes := strings.TrimSpace(lines[i+1])
						if nextHeader != "" && len(nextDashes) >= 3 && allDashes(nextDashes) {
							break
						}
					}
					body = append(body, lines[i])
					i++
				}
				result[sectionName] = body
				continue
			}
		}
		i++
	}

	return result
}

// numpyEntry is one entry of a Parameters, Returns or Yields body: an
// unindented header line and the more indented lines that describe it.
type numpyEntry struct {
	header      string
	description string
}

// splitNumpyEntries splits a section body into entries. Every line indented no
// more than the body's least indented line starts an entry, so consecutive
// headers without descriptions stay separate entries.
func splitNumpyEntries(lines []string) []numpyEntry {
	base := -1
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if indent := leadingSpaces(line); base < 0 || indent < base {
			base = indent
		}
	}

	var entries []numpyEntry
	var desc []string
	flush := func() {
		if len(entries) > 0 {
			entries[len(entries)-1].description = strings.Join(desc, " ")
		}
		desc = nil
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
		case leadingSpaces(line) <= base:
			flush()
			entries = append(entries, numpyEntry{header: trimmed})
		case len(entries) > 0:
			desc = append(desc, trimmed)
		}
	}
	flush()
	return entries
}

// parseNumpyParams parses the body of a Parameters or Other Parameters section.
// An entry may name several parameters ("x1, x2 : array_like"), which share its
// type and description.
func parseNumpyParams(lines []string) []*model.DocParam {
	var params []*model.DocParam
	for _, entry := range splitNumpyEntries(lines) {
		names, typ := cutNumpyHeader(entry.header)
		typ = stripNumpyOptional(typ)
		for name := range strings.SplitSeq(names, ",") {
			if name = strings.TrimSpace(name); name != "" {
				params = append(params, &model.DocParam{Name: name, Type: typ, Description: entry.description})
			}
		}
	}
	return params
}

// cutNumpyHeader splits "names : type". Many docstrings, joblib's among them,
// write "names: type", so a colon with no space before it counts when what comes
// before it is a plain name list.
func cutNumpyHeader(header string) (names, typ string) {
	if names, typ, ok := strings.Cut(header, " : "); ok {
		return names, typ
	}
	if names, typ, ok := strings.Cut(header, ":"); ok && isNameList(names) {
		return names, typ
	}
	return header, ""
}

// isNameList reports whether s is identifiers separated by commas, as in "x1, x2"
// or "*args".
func isNameList(s string) bool {
	for name := range strings.SplitSeq(s, ",") {
		name = strings.TrimLeft(strings.TrimSpace(name), "*")
		if name == "" || strings.ContainsFunc(name, func(r rune) bool {
			return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			return false
		}
	}
	return true
}

// stripNumpyOptional removes the ", optional" marker NumPy appends to a type:
// the signature shows the default, so the marker only clutters the type.
func stripNumpyOptional(typ string) string {
	typ = strings.TrimSpace(typ)
	if before, ok := strings.CutSuffix(typ, ", optional"); ok {
		return strings.TrimSpace(before)
	}
	return typ
}

// parseNumpyReturn parses the body of a Returns or Yields section. An entry is
// "name : type" or just "type". One entry fills Name, Type and Description.
// Several entries have no single type, so they merge into one description that
// names each value.
func parseNumpyReturn(lines []string) *model.DocReturn {
	entries := splitNumpyEntries(lines)
	if len(entries) == 0 {
		return &model.DocReturn{}
	}
	parse := func(e numpyEntry) *model.DocReturn {
		ret := &model.DocReturn{Description: e.description}
		if name, typ, ok := strings.Cut(e.header, " : "); ok {
			ret.Name, ret.Type = strings.TrimSpace(name), stripNumpyOptional(typ)
		} else {
			ret.Type = e.header
		}
		return ret
	}
	if len(entries) == 1 {
		return parse(entries[0])
	}

	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		r := parse(e)
		label := r.Name
		switch {
		case label == "":
			label = r.Type
		case r.Type != "":
			label += " (" + r.Type + ")"
		}
		if r.Description != "" {
			label += ": " + r.Description
		}
		parts = append(parts, label)
	}
	return &model.DocReturn{Description: strings.Join(parts, " ")}
}

// parseNumpyRaises parses the body of a Raises section into []*DocRaises.
// Structure mirrors Parameters: exception type on header line, indented description.
func parseNumpyRaises(lines []string) []*model.DocRaises {
	var raises []*model.DocRaises

	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			i++
			continue
		}

		indent := leadingSpaces(line)

		// Determine if this is a header by checking the next non-empty line's indent.
		isHeader := false
		for j := i + 1; j < len(lines); j++ {
			next := lines[j]
			if strings.TrimSpace(next) == "" {
				continue
			}
			if leadingSpaces(next) > indent {
				isHeader = true
			}
			break
		}

		if !isHeader {
			hasMore := false
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) != "" {
					hasMore = true
					break
				}
			}
			if !hasMore {
				isHeader = true
			}
		}

		if isHeader {
			r := &model.DocRaises{Type: trimmed}
			i++
			var descLines []string
			for i < len(lines) {
				next := lines[i]
				nextTrimmed := strings.TrimSpace(next)
				if nextTrimmed == "" {
					i++
					continue
				}
				if leadingSpaces(next) <= indent {
					break
				}
				descLines = append(descLines, nextTrimmed)
				i++
			}
			r.Description = strings.Join(descLines, " ")
			raises = append(raises, r)
		} else {
			i++
		}
	}

	return raises
}

// leadingSpaces counts the number of leading space/tab characters in s.
func leadingSpaces(s string) int {
	count := 0
	for _, c := range s {
		if c == ' ' || c == '\t' {
			count++
		} else {
			break
		}
	}
	return count
}

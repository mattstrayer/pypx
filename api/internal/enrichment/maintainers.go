package enrichment

import (
	"regexp"
	"strings"

	"github.com/pypx/api/internal/pypi"
)

// Maintainer represents a single package author or maintainer.
type Maintainer struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

var angleEmailRe = regexp.MustCompile(`^(.*?)\s*<([^>]+)>\s*$`)

// ParseMaintainers extracts a structured list of people from PyPI package
// metadata: the maintainers first, then the authors, because the maintainer
// fields name who looks after a package now and the author fields often name
// whoever started it. A person listed in both appears once.
func ParseMaintainers(info pypi.PackageInfo) []Maintainer {
	// An empty list, not nil: the API sends it as [] and the page reads it with .slice.
	out := []Maintainer{}
	for _, p := range append(
		parsePeople(info.MaintainerEmail, info.Maintainer),
		parsePeople(info.AuthorEmail, info.Author)...,
	) {
		out = addPerson(out, p)
	}
	return out
}

// parsePeople reads one email/name field pair. It prefers the email field
// (RFC 2822 "Name <addr>" format) and falls back to the plain name field.
func parsePeople(emailField, nameField string) []Maintainer {
	if emailField != "" {
		if m := parseMaintainersFromEmailField(emailField, nameField); len(m) > 0 {
			return m
		}
	}
	var result []Maintainer
	for _, name := range splitNames(nameField) {
		result = append(result, Maintainer{Name: name})
	}
	return result
}

// addPerson appends p unless the list already has the same person, matched by
// email or by name regardless of case. A match that lacks an email takes p's.
func addPerson(list []Maintainer, p Maintainer) []Maintainer {
	for i, existing := range list {
		sameEmail := p.Email != "" && strings.EqualFold(existing.Email, p.Email)
		sameName := p.Name != "" && strings.EqualFold(existing.Name, p.Name)
		if sameEmail || sameName {
			if list[i].Email == "" {
				list[i].Email = p.Email
			}
			if list[i].Name == "" {
				list[i].Name = p.Name
			}
			return list
		}
	}
	return append(list, p)
}

// parseMaintainersFromEmailField parses a comma-separated list of
// "Name <email>" entries. nameField is used as a fallback when the email
// entry contains no name portion.
func parseMaintainersFromEmailField(emailField, nameField string) []Maintainer {
	entries := splitEmailList(emailField)
	names := splitNames(nameField)

	var result []Maintainer
	for i, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		m := parseOneEntry(entry)
		// If the email field didn't include a name, use the positional name.
		if m.Name == "" && i < len(names) {
			m.Name = names[i]
		}
		if m.Name != "" || m.Email != "" {
			result = append(result, m)
		}
	}
	return result
}

// splitEmailList splits on commas that are not inside angle brackets.
// It only splits on a comma at depth 0 if what comes before the comma looks like
// a complete entry (has an email or angle brackets).
// This handles cases like "Smith, John <john@example.com>" correctly (one entry with comma in name).
func splitEmailList(s string) []string {
	var parts []string
	depth, start := 0, 0
	for i, ch := range s {
		switch ch {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				// Only split if what precedes this comma looks like a complete entry
				before := strings.TrimSpace(s[start:i])
				if before != "" && (strings.Contains(before, "@") || strings.Contains(before, ">")) {
					// It looks complete (has email or closed angle bracket), so split here
					parts = append(parts, s[start:i])
					start = i + 1
				}
			}
		}
	}
	return append(parts, s[start:])
}

// splitNames splits a plain name field on commas or semicolons.
func splitNames(s string) []string {
	if s == "" {
		return nil
	}
	var names []string
	for _, n := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' }) {
		n = strings.TrimSpace(n)
		if n != "" {
			names = append(names, n)
		}
	}
	return names
}

func parseOneEntry(s string) Maintainer {
	if m := angleEmailRe.FindStringSubmatch(s); m != nil {
		return Maintainer{
			Name:  strings.TrimSpace(m[1]),
			Email: strings.TrimSpace(m[2]),
		}
	}
	if strings.Contains(s, "@") {
		return Maintainer{Email: s}
	}
	return Maintainer{Name: s}
}

// docURLKeys are checked in priority order against project_urls keys
// (case-insensitive) to find the documentation URL.
var docURLKeys = []string{"documentation", "docs", "doc"}

// ExtractDocURL returns the documentation URL from a project_urls map,
// or an empty string if no documentation link is found.
func ExtractDocURL(projectURLs map[string]string) string {
	if len(projectURLs) == 0 {
		return ""
	}
	lower := make(map[string]string, len(projectURLs))
	for k, v := range projectURLs {
		lower[strings.ToLower(k)] = v
	}
	for _, key := range docURLKeys {
		if url, ok := lower[key]; ok {
			return url
		}
	}
	return ""
}

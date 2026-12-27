package enrichment

import (
	"regexp"
	"strings"
)

// Dependency represents a single package dependency with an optional version constraint.
type Dependency struct {
	Name       string `json:"name"`
	Constraint string `json:"constraint"`
	// Marker is the PEP 508 environment marker that gates the dependency, such
	// as `python_version < "3.11"`, with any `extra == "..."` clause removed
	// because extras are already grouped in DependencyTree.Extras.
	Marker string `json:"marker,omitempty"`
}

// DependencyTree holds required dependencies and extras-grouped dependencies.
type DependencyTree struct {
	Required []Dependency            `json:"required"`
	Extras   map[string][]Dependency `json:"extras"`
}

// RequiredCount returns how many distinct projects Required names. A project
// listed twice with different markers or constraints counts once.
func (t DependencyTree) RequiredCount() int {
	names := make(map[string]struct{}, len(t.Required))
	for _, d := range t.Required {
		names[NormalizeName(d.Name)] = struct{}{}
	}
	return len(names)
}

// ParseDependencies parses a PEP 508 requires_dist list into a DependencyTree.
// A dependency whose marker names `extra == "name"` (in either quote style,
// possibly or-joined) is grouped under Extras by the PEP 685 normalized name;
// all others go to Required. The environment marker stays on the dependency.
// Both collections are always non-nil, and an identical requirement is listed
// once per group.
func ParseDependencies(requiresDist []string) DependencyTree {
	tree := DependencyTree{
		Required: []Dependency{},
		Extras:   map[string][]Dependency{},
	}

	for _, raw := range requiresDist {
		depPart, marker, _ := strings.Cut(raw, ";")
		dep := parseDep(strings.TrimSpace(depPart))

		for _, place := range placeMarker(marker) {
			dep.Marker = place.marker
			if place.extra == "" {
				tree.Required = appendUnique(tree.Required, dep)
			} else {
				tree.Extras[place.extra] = appendUnique(tree.Extras[place.extra], dep)
			}
		}
	}

	return tree
}

func appendUnique(deps []Dependency, d Dependency) []Dependency {
	for _, existing := range deps {
		if existing == d {
			return deps
		}
	}
	return append(deps, d)
}

// inlineConstraintRe matches the first version operator in an inline specifier
// like "botocore<1.43.0,>=1.42.88" (no parentheses).
var inlineConstraintRe = regexp.MustCompile(`[><=!~]`)

// parseDep extracts the package name and version constraint from a dep specifier
// like "charset-normalizer (<4,>=2)" or "click (>=7.0)" or "requests" or
// the inline PEP 508 form "botocore<1.43.0,>=1.42.88".
func parseDep(s string) Dependency {
	// Handle the PEP 508 direct-reference form "name @ url" first. A normalized
	// package name can never contain '@', and the env-marker ';' part was
	// already split off by the caller.
	if atIdx := strings.Index(s, "@"); atIdx > 0 {
		return Dependency{
			Name:       stripExtras(strings.TrimSpace(s[:atIdx])),
			Constraint: strings.TrimSpace(s[atIdx+1:]),
		}
	}

	openIdx := strings.Index(s, "(")
	if openIdx == -1 {
		// Try inline constraint form: split on the first version operator character.
		if loc := inlineConstraintRe.FindStringIndex(s); loc != nil {
			return Dependency{
				Name:       stripExtras(strings.TrimSpace(s[:loc[0]])),
				Constraint: strings.TrimSpace(s[loc[0]:]),
			}
		}
		return Dependency{Name: stripExtras(strings.TrimSpace(s)), Constraint: ""}
	}

	name := stripExtras(strings.TrimSpace(s[:openIdx]))
	closeIdx := strings.LastIndex(s, ")")
	constraint := ""
	if closeIdx > openIdx {
		constraint = strings.TrimSpace(s[openIdx+1 : closeIdx])
	}

	return Dependency{Name: name, Constraint: constraint}
}

// stripExtras removes a trailing [extras] group from a dependency name:
// "celery[redis]" -> "celery".
func stripExtras(name string) string {
	if i := strings.Index(name, "["); i >= 0 && strings.HasSuffix(name, "]") {
		return strings.TrimSpace(name[:i])
	}
	return name
}

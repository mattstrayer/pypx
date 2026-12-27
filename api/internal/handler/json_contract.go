package handler

import (
	"github.com/pypx/api/internal/changelog"
	"github.com/pypx/api/internal/textfmt"
)

// The JSON bodies of GET /api/compare and GET /api/packages/{name}/diff. They
// are separate from textfmt's input structs, which carry no JSON tags, so
// renaming a field in the text renderer cannot change the public API. Every
// list is sent as [] rather than null, as the generated OpenAPI contract says.

type CompareInput struct {
	Skipped  []SkippedPackage      `json:"skipped"`
	Packages []ComparePackageInput `json:"packages"`
}
type SkippedPackage struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}
type ComparePackageInput struct {
	Name             string `json:"name"`
	Version          string `json:"version"`
	Summary          string `json:"summary"`
	License          string `json:"license"`
	PythonMin        string `json:"python_min"`
	InstallSize      int64  `json:"install_size"`
	ModuleFormat     string `json:"module_format"`
	LastReleasedDate string `json:"last_released_date"`
	ReleasesLast12Mo int    `json:"releases_last_12mo"`
	DepCount         int    `json:"dep_count"`
	Downloads30d     int64  `json:"downloads_30d"`
	VulnCount        *int   `json:"vuln_count"`
	Typed            string `json:"typed"`
	RepoURL          string `json:"repo_url"`
	DocURL           string `json:"doc_url"`
}
type DiffInput struct {
	Package               string            `json:"package"`
	From                  string            `json:"from"`
	To                    string            `json:"to"`
	Changelog             []changelog.Entry `json:"changelog"`
	ChangelogUnavailable  string            `json:"changelog_unavailable"`
	DepChanges            DepDiff           `json:"dep_changes"`
	DepChangesUnavailable string            `json:"dep_changes_unavailable"`
	APIChanges            APIDiff           `json:"api_changes"`
	APIChangesUnavailable string            `json:"api_changes_unavailable"`
}
type DepDiff struct {
	Added   []string  `json:"added"`
	Removed []string  `json:"removed"`
	Bumped  []DepBump `json:"bumped"`
}
type DepBump struct {
	Name           string `json:"name"`
	FromConstraint string `json:"from_constraint"`
	ToConstraint   string `json:"to_constraint"`
}
type APIDiff struct {
	Added            []string    `json:"added"`
	Removed          []string    `json:"removed"`
	Changed          []APIChange `json:"changed"`
	AddedTruncated   int         `json:"added_truncated"`
	RemovedTruncated int         `json:"removed_truncated"`
	ChangedTruncated int         `json:"changed_truncated"`
}
type APIChange struct {
	Path    string `json:"path"`
	FromSig string `json:"from_sig"`
	ToSig   string `json:"to_sig"`
}

// nonNil returns s, or an empty slice when s is nil, so it encodes as [] not null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func compareResponse(in *textfmt.CompareInput) CompareInput {
	out := CompareInput{Skipped: make([]SkippedPackage, 0, len(in.Skipped)), Packages: make([]ComparePackageInput, 0, len(in.Packages))}
	for _, v := range in.Skipped {
		out.Skipped = append(out.Skipped, SkippedPackage(v))
	}
	for _, v := range in.Packages {
		out.Packages = append(out.Packages, ComparePackageInput(v))
	}
	return out
}
func diffResponse(in *textfmt.DiffInput) DiffInput {
	d := in.DepChanges
	a := in.APIChanges
	out := DiffInput{Package: in.Package, From: in.From, To: in.To, Changelog: nonNil(in.Changelog), ChangelogUnavailable: in.ChangelogUnavailable,
		DepChanges: DepDiff{Added: nonNil(d.Added), Removed: nonNil(d.Removed), Bumped: make([]DepBump, 0, len(d.Bumped))}, DepChangesUnavailable: in.DepChangesUnavailable,
		APIChanges: APIDiff{Added: nonNil(a.Added), Removed: nonNil(a.Removed), Changed: make([]APIChange, 0, len(a.Changed)), AddedTruncated: a.AddedTruncated, RemovedTruncated: a.RemovedTruncated, ChangedTruncated: a.ChangedTruncated}, APIChangesUnavailable: in.APIChangesUnavailable}
	for _, v := range d.Bumped {
		out.DepChanges.Bumped = append(out.DepChanges.Bumped, DepBump(v))
	}
	for _, v := range a.Changed {
		out.APIChanges.Changed = append(out.APIChanges.Changed, APIChange(v))
	}
	return out
}

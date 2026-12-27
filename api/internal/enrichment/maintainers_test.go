package enrichment_test

import (
	"testing"

	"github.com/pypx/api/internal/enrichment"
	"github.com/pypx/api/internal/pypi"
)

func TestParseMaintainers(t *testing.T) {
	tests := []struct {
		name string
		info pypi.PackageInfo
		want []enrichment.Maintainer
	}{
		{
			name: "rfc2822 author email with name",
			info: pypi.PackageInfo{
				AuthorEmail: "Kenneth Reitz <me@kennethreitz.org>",
			},
			want: []enrichment.Maintainer{
				{Name: "Kenneth Reitz", Email: "me@kennethreitz.org"},
			},
		},
		{
			name: "multiple authors in email field",
			info: pypi.PackageInfo{
				AuthorEmail: "Alice <alice@example.com>, Bob <bob@example.com>",
			},
			want: []enrichment.Maintainer{
				{Name: "Alice", Email: "alice@example.com"},
				{Name: "Bob", Email: "bob@example.com"},
			},
		},
		{
			name: "bare email only",
			info: pypi.PackageInfo{
				AuthorEmail: "someone@example.com",
			},
			want: []enrichment.Maintainer{
				{Email: "someone@example.com"},
			},
		},
		{
			name: "separate author name field",
			info: pypi.PackageInfo{
				Author:      "Guido van Rossum",
				AuthorEmail: "",
			},
			want: []enrichment.Maintainer{
				{Name: "Guido van Rossum"},
			},
		},
		{
			name: "maintainer fields used when author is empty",
			info: pypi.PackageInfo{
				Author:          "",
				AuthorEmail:     "",
				Maintainer:      "Django Software Foundation",
				MaintainerEmail: "foundation@djangoproject.com",
			},
			want: []enrichment.Maintainer{
				{Name: "Django Software Foundation", Email: "foundation@djangoproject.com"},
			},
		},
		{
			name: "empty fields returns nil",
			info: pypi.PackageInfo{},
			want: nil,
		},
		{
			name: "comma in display name inside angle brackets not treated as separator",
			info: pypi.PackageInfo{
				AuthorEmail: "Smith, John <john@example.com>",
			},
			want: []enrichment.Maintainer{
				{Name: "Smith, John", Email: "john@example.com"},
			},
		},
		{
			name: "bare email in email field uses positional author name",
			info: pypi.PackageInfo{
				Author:      "Kenneth Reitz",
				AuthorEmail: "me@kennethreitz.org",
			},
			want: []enrichment.Maintainer{
				{Name: "Kenneth Reitz", Email: "me@kennethreitz.org"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := enrichment.ParseMaintainers(tt.info)
			if len(got) != len(tt.want) {
				t.Fatalf("ParseMaintainers() returned %d items, want %d\ngot:  %+v\nwant: %+v",
					len(got), len(tt.want), got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("item %d: got %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// PYPX-18 audit, P12: ParseMaintainers returned as soon as an author matched,
// so requests listed Kenneth Reitz only and never its current maintainers.
func TestParseMaintainers_ReadsMaintainerFieldsBesideAuthors(t *testing.T) {
	tests := []struct {
		name string
		info pypi.PackageInfo
		want []enrichment.Maintainer
	}{
		{
			// requests, as PyPI serves it.
			name: "maintainers come first, then the author",
			info: pypi.PackageInfo{
				AuthorEmail:     "Kenneth Reitz <me@kennethreitz.org>",
				MaintainerEmail: "Ian Stapleton Cordasco <graffatcolmingov@gmail.com>, Nate Prewitt <nate.prewitt@gmail.com>",
			},
			want: []enrichment.Maintainer{
				{Name: "Ian Stapleton Cordasco", Email: "graffatcolmingov@gmail.com"},
				{Name: "Nate Prewitt", Email: "nate.prewitt@gmail.com"},
				{Name: "Kenneth Reitz", Email: "me@kennethreitz.org"},
			},
		},
		{
			name: "plain author name no longer hides the maintainer",
			info: pypi.PackageInfo{Author: "Tom Christie", Maintainer: "Kar Petrosyan"},
			want: []enrichment.Maintainer{{Name: "Kar Petrosyan"}, {Name: "Tom Christie"}},
		},
		{
			name: "the same person in both fields appears once, matched by email",
			info: pypi.PackageInfo{
				AuthorEmail:     "Alice <alice@example.com>",
				MaintainerEmail: "Alice B. <ALICE@example.com>",
			},
			want: []enrichment.Maintainer{{Name: "Alice B.", Email: "ALICE@example.com"}},
		},
		{
			name: "a name-only match gains the email the other field has",
			info: pypi.PackageInfo{
				Author:          "Nate Prewitt",
				Maintainer:      "nate prewitt",
				MaintainerEmail: "",
				AuthorEmail:     "Nate Prewitt <nate.prewitt@gmail.com>",
			},
			want: []enrichment.Maintainer{{Name: "nate prewitt", Email: "nate.prewitt@gmail.com"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := enrichment.ParseMaintainers(tt.info)
			if len(got) != len(tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("item %d: got %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestExtractDocURL(t *testing.T) {
	tests := []struct {
		name        string
		projectURLs map[string]string
		want        string
	}{
		{
			name:        "documentation key",
			projectURLs: map[string]string{"Documentation": "https://docs.example.com"},
			want:        "https://docs.example.com",
		},
		{
			name:        "case insensitive docs key",
			projectURLs: map[string]string{"docs": "https://docs.example.com"},
			want:        "https://docs.example.com",
		},
		{
			name:        "no doc url returns empty",
			projectURLs: map[string]string{"Source": "https://github.com/example/pkg"},
			want:        "",
		},
		{
			name:        "nil map returns empty",
			projectURLs: nil,
			want:        "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := enrichment.ExtractDocURL(tt.projectURLs)
			if got != tt.want {
				t.Errorf("ExtractDocURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

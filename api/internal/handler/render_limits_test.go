package handler

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/pypx/api/internal/changelog"
	"github.com/pypx/api/internal/pypi"
)

// Any package can name a repository whose releases or changelog hold
// megabytes of text. The changelog response is rendered, encoded and cached
// whole, so each limit bounds that work.

func TestLimitEntries_KeepsNewestEntries(t *testing.T) {
	entries := make([]changelog.Entry, maxChangelogEntries+50)
	for i := range entries {
		entries[i] = changelog.Entry{Version: fmt.Sprintf("1.%d.0", len(entries)-i), Body: "fix"}
	}

	got := limitEntries(entries)

	if len(got) != maxChangelogEntries {
		t.Fatalf("kept %d entries, want %d", len(got), maxChangelogEntries)
	}
	if got[0].Version != entries[0].Version || got[len(got)-1].Version != entries[maxChangelogEntries-1].Version {
		t.Errorf("kept versions %s..%s, want the first %d of the input", got[0].Version, got[len(got)-1].Version, maxChangelogEntries)
	}
}

func TestLimitEntries_CutsAnEntryBodyOnARuneBoundary(t *testing.T) {
	// "é" is two bytes. After one ASCII byte, every é starts at an odd offset, so
	// a byte cut at the even limit falls inside a rune.
	body := "a" + strings.Repeat("é", maxEntryBodyBytes)

	got := limitEntries([]changelog.Entry{{Version: "1.0.0", Body: body}})

	if len(got) != 1 {
		t.Fatalf("kept %d entries, want 1", len(got))
	}
	b := got[0].Body
	if len(b) > maxEntryBodyBytes+len(entryBodyTruncated) {
		t.Errorf("body is %d bytes, want at most %d", len(b), maxEntryBodyBytes+len(entryBodyTruncated))
	}
	if !strings.HasSuffix(b, entryBodyTruncated) {
		t.Errorf("body does not end with the truncation marker: ...%q", b[len(b)-20:])
	}
	if !utf8.ValidString(b) {
		t.Error("cut body is not valid UTF-8")
	}
}

func TestLimitEntries_LeavesSmallEntriesAlone(t *testing.T) {
	in := []changelog.Entry{{Version: "2.0.0", Body: "## Changes\n- a"}, {Version: "1.0.0", Body: "first"}}

	got := limitEntries(append([]changelog.Entry(nil), in...))

	if len(got) != 2 || got[0] != in[0] || got[1] != in[1] {
		t.Errorf("limitEntries changed small entries: %+v", got)
	}
}

// 100 entries of 100 KiB each is what GitHub's releases API can return. Their
// bodies together must stay under the total budget.
func TestLimitEntries_BoundsTotalBodyBytes(t *testing.T) {
	entries := make([]changelog.Entry, 100)
	for i := range entries {
		entries[i] = changelog.Entry{Version: fmt.Sprintf("1.%d.0", 100-i), Body: strings.Repeat("x", 100<<10)}
	}

	got := limitEntries(entries)

	total := 0
	for _, e := range got {
		total += len(e.Body)
	}
	if total > maxChangelogBodyBytes {
		t.Errorf("kept %d body bytes, want at most %d", total, maxChangelogBodyBytes)
	}
	if len(got) == 0 || len(got) == len(entries) {
		t.Errorf("kept %d of %d entries, want some but not all", len(got), len(entries))
	}
}

func TestCutDescription(t *testing.T) {
	fits := strings.Repeat("a", maxRenderedDescription)
	if got, cut := cutDescription(fits); cut || got != fits {
		t.Errorf("a description of exactly the cap was cut (cut=%v, len=%d)", cut, len(got))
	}

	t.Run("prefers a line break near the cap", func(t *testing.T) {
		desc := strings.Repeat("a", maxRenderedDescription-100) + "\n" + strings.Repeat("b", 500)
		got, cut := cutDescription(desc)
		if !cut || len(got) != maxRenderedDescription-100 {
			t.Errorf("cut=%v len=%d, want a cut at the line break (%d)", cut, len(got), maxRenderedDescription-100)
		}
	})

	t.Run("ignores a line break far from the cap", func(t *testing.T) {
		desc := "short first line\n" + strings.Repeat("a", maxRenderedDescription)
		got, cut := cutDescription(desc)
		if !cut || len(got) != maxRenderedDescription {
			t.Errorf("cut=%v len=%d, want a cut at the cap (%d), not after the first line", cut, len(got), maxRenderedDescription)
		}
	})

	t.Run("cuts on a rune boundary", func(t *testing.T) {
		// One ASCII byte first puts every é at an odd offset, so the even cap
		// falls inside a rune.
		got, cut := cutDescription("a" + strings.Repeat("é", maxRenderedDescription))
		if !cut || !utf8.ValidString(got) {
			t.Errorf("cut=%v valid=%v, want a cut that is valid UTF-8", cut, utf8.ValidString(got))
		}
	})
}

func TestRenderDescription_NoticeAfterACut(t *testing.T) {
	info := pypi.PackageInfo{
		Name:            "big pkg",
		DescriptionType: "text/markdown",
		Description:     "# Title\n\n" + strings.Repeat("word ", maxRenderedDescription/5),
	}

	got := renderDescription(info)

	if !strings.Contains(got, "<h1>Title</h1>") {
		t.Error("the part inside the cap was not rendered")
	}
	want := `<a href="https://pypi.org/project/big%20pkg/">PyPI</a>`
	if !strings.Contains(got, want) {
		t.Errorf("no notice linking to %s after the cut text", want)
	}

	small := renderDescription(pypi.PackageInfo{Name: "x", DescriptionType: "text/markdown", Description: "# Title"})
	if strings.Contains(small, "too long") {
		t.Errorf("a short description got the notice: %q", small)
	}
}

// The plain-text, summary and compare endpoints never show the rendered HTML,
// so their builder must not render it.
func TestBuildPackageMetadata_DoesNotRenderDescription(t *testing.T) {
	r := &pypi.PyPIResponse{Info: pypi.PackageInfo{
		Name:            "pkg",
		Version:         "1.0.0",
		DescriptionType: "text/markdown",
		Description:     "# Title\n\nbody",
	}}

	meta := buildPackageMetadata(r)
	full := buildPackageResponse(r)

	if meta.DescriptionHTML != "" {
		t.Errorf("buildPackageMetadata rendered %q", meta.DescriptionHTML)
	}
	if !strings.Contains(full.DescriptionHTML, "<h1>Title</h1>") {
		t.Errorf("buildPackageResponse DescriptionHTML = %q, want the rendered markdown", full.DescriptionHTML)
	}
	if meta.Name != full.Name || meta.Version != full.Version || meta.Description != full.Description {
		t.Errorf("the two builders disagree on metadata: %+v vs %+v", meta, full)
	}
}

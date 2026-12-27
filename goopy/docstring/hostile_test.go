package docstring

import (
	"runtime"
	"strings"
	"testing"
)

// A docstring is as long as its source file may be, so a description that continues
// for a hundred thousand lines is a small file. Joining each line to the text so far
// copied that text every time: ten gigabytes for this fixture.

const continuationLines = 100_000

// allocated returns the heap that f allocates in total.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestLongDescriptionsAreJoinedInLinearTime(t *testing.T) {
	lines := strings.Repeat("    word\n", continuationLines)

	for _, tc := range []struct {
		name  string
		raw   string
		field func(raw string) string
	}{
		{"sphinx param", ":param x: first\n" + lines, func(raw string) string { return parseSphinx(raw).Params[0].Description }},
		{"sphinx param repeated", strings.Repeat(":param x: word\n", continuationLines), func(raw string) string { return parseSphinx(raw).Params[0].Description }},
		{"sphinx returns", ":returns: first\n" + lines, func(raw string) string { return parseSphinx(raw).Returns.Description }},
		{"sphinx returns repeated", strings.Repeat(":returns: word\n", continuationLines), func(raw string) string { return parseSphinx(raw).Returns.Description }},
		{"sphinx raises", ":raises ValueError: first\n" + lines, func(raw string) string { return parseSphinx(raw).Raises[0].Description }},
		{"google param", "Args:\n    x: first\n" + strings.Repeat("        word\n", continuationLines), func(raw string) string { return parseGoogle(raw).Params[0].Description }},
		{"google raises", "Raises:\n    ValueError: first\n" + strings.Repeat("        word\n", continuationLines), func(raw string) string { return parseGoogle(raw).Raises[0].Description }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			alloc := allocated(func() { got = tc.field(tc.raw) })
			if !strings.HasSuffix(got, "word word") || strings.Count(got, "word") < continuationLines {
				t.Errorf("description has %d words, want at least %d", strings.Count(got, "word"), continuationLines)
			}
			if limit := uint64(len(tc.raw))*8 + 8<<20; alloc > limit {
				t.Errorf("allocated %d MiB for %d bytes of docstring, want under %d MiB", alloc>>20, len(tc.raw), limit>>20)
			}
		})
	}

	// Joined text is the same as appending one line at a time.
	if got := parseSphinx(":param x: first\n" + strings.Repeat("    word\n", 3)).Params[0].Description; got != "first word word word" {
		t.Errorf("description = %q, want %q", got, "first word word word")
	}
}

package handler

import "testing"

// The data-correctness audit requires diff ranges to follow PEP 440 ordering.
func TestDiffPEP440Ordering(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"2.0.0rc1", "2.0.0"},
		{"1.0.dev1", "1.0a1"},
		{"1.0", "1.0.post1"},
		{"9.9", "1!1.0"},
	} {
		if err := validateDiffParams(tc.from, tc.to); err != "" {
			t.Errorf("%s to %s: %s", tc.from, tc.to, err)
		}
	}
}

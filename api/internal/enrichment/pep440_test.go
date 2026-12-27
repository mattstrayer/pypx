package enrichment

import "testing"

// The audit requires PEP 440 version ordering, including prereleases and epochs.
func TestComparePEP440(t *testing.T) {
	ordered := []string{"1.0.dev1", "1.0a1.dev1", "1.0a1", "1.0b1", "1.0rc1", "1.0", "1.0+abc", "1.0+1", "1.0.post1.dev1", "1.0.post1", "1!1.0"}
	for i := range ordered {
		for j := range ordered {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := Compare(ordered[i], ordered[j]); got != want {
				t.Errorf("Compare(%q, %q) = %d, want %d", ordered[i], ordered[j], got, want)
			}
		}
	}
	// Plain dotted-number cases the handler's old comparator already covered.
	for _, c := range []struct {
		a, b string
		want int
	}{{"5.2.0", "5.1.3", 1}, {"5.1.3", "5.2.0", -1}, {"5.2.0", "5.2.0", 0}, {"10.0.0", "9.9.9", 1}, {"1.0", "1.0.1", -1}, {"1.9", "1.10", -1}} {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	for _, pair := range [][2]string{{"v1.0-1", "1.0.post1"}, {"1.0-alpha", "1.0a0"}, {"01.0", "1"}} {
		if got := Compare(pair[0], pair[1]); got != 0 {
			t.Errorf("Compare(%q, %q) = %d, want 0", pair[0], pair[1], got)
		}
	}
}

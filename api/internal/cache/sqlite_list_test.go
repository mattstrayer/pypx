package cache_test

import (
	"testing"

	"github.com/pypx/api/internal/cache"
)

func TestListPackageNames(t *testing.T) {
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("new cache: %v", err)
	}
	defer c.Close()

	// The PYPX_RELEASES_SOURCE rollout keeps its pages under pkg:compare: and
	// pkg:simple:; the cached-packages sitemap must list each package by its
	// name, once, whichever mode built its page.
	for _, key := range []string{"pkg:requests", "pkg:flask", "pkg:simple:requests", "pkg:compare:django", "stats:requests:4w"} {
		if err := c.Set(key, []byte(`{}`), 0); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}

	names, err := c.ListPackageNames()
	if err != nil {
		t.Fatalf("ListPackageNames: %v", err)
	}

	if len(names) != 3 {
		t.Fatalf("expected 3 names, got %d: %v", len(names), names)
	}

	got := make(map[string]bool)
	for _, n := range names {
		got[n] = true
	}
	for _, want := range []string{"requests", "flask", "django"} {
		if !got[want] {
			t.Errorf("expected %q in names, got %v", want, names)
		}
	}
}

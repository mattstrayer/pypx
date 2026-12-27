package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// chi's timeout middleware only sets a context deadline, so a query that ignores
// its context keeps running after the client is answered. Search must hand the
// context to SQLite, which then stops the query.
//
// The corpus is 50,000 packages whose summaries all contain the query word. On
// a development machine the 200-word query takes about 1 s to finish; the test
// gives it 20 ms, so a Search that ignores ctx returns no error and fails here.
func TestSearch_DeadlineInterruptsAQueryInFlight(t *testing.T) {
	idx := mustNewIndex(t)
	words := []string{"python", "library", "client", "api", "tool", "data", "web", "http", "test", "plugin"}
	batch := make([]PackageEntry, 0, 5000)
	for i := 0; i < 50000; i++ {
		summary := fmt.Sprintf("A %s %s %s for %s", words[i%10], words[(i/10)%10], words[(i/100)%10], words[(i/7)%10])
		batch = append(batch, PackageEntry{Name: fmt.Sprintf("pkg-%d", i), Summary: summary, Downloads: int64(i)})
		if len(batch) == cap(batch) {
			if err := idx.UpsertBatch(batch); err != nil {
				t.Fatal(err)
			}
			batch = batch[:0]
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := idx.Search(ctx, strings.Repeat("python ", 200), 20)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Search error = %v, want context.DeadlineExceeded", err)
	}
}

func TestLookup_HonoursContext(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.Upsert(PackageEntry{Name: "requests", Downloads: 1}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := idx.Lookup(ctx, "requests")

	if !errors.Is(err, context.Canceled) {
		t.Errorf("Lookup error = %v, want context.Canceled", err)
	}
}

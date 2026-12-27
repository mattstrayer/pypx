//go:build unix

package search

import (
	"context"
	"encoding/json"
	"os"
	"syscall"
	"testing"
	"time"
)

// The tests below run against PyPI's real data and skip unless two files are
// named, because the index is 980K names and loading it takes seconds:
//
//	PYPX_BENCH_SIMPLE  the simple index, fetched with
//	                   curl -H 'Accept: application/vnd.pypi.simple.v1+json' https://pypi.org/simple/
//	PYPX_BENCH_TOP     the 30-day downloads dataset,
//	                   https://hugovk.dev/top-pypi-packages/top-pypi-packages-30-days.min.json
//
//	PYPX_BENCH_SIMPLE=... PYPX_BENCH_TOP=... go test ./internal/search -run RealIndex -bench RealIndex
//
// They build the index with the worker's own calls (5,000-name batches), so
// they time what production runs.

func buildRealIndex(tb testing.TB) *Index {
	tb.Helper()
	simplePath, topPath := os.Getenv("PYPX_BENCH_SIMPLE"), os.Getenv("PYPX_BENCH_TOP")
	if simplePath == "" || topPath == "" {
		tb.Skip("set PYPX_BENCH_SIMPLE and PYPX_BENCH_TOP to run against PyPI's real data")
	}

	var simple struct {
		Projects []struct {
			Name string `json:"name"`
		} `json:"projects"`
	}
	var top struct {
		Rows []struct {
			Project       string `json:"project"`
			DownloadCount int64  `json:"download_count"`
		} `json:"rows"`
	}
	for path, dst := range map[string]any{simplePath: &simple, topPath: &top} {
		raw, err := os.ReadFile(path)
		if err != nil {
			tb.Fatalf("read %s: %v", path, err)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			tb.Fatalf("decode %s: %v", path, err)
		}
	}

	idx, err := NewIndex(tb.TempDir() + "/real.db")
	if err != nil {
		tb.Fatalf("NewIndex: %v", err)
	}
	tb.Cleanup(func() { idx.Close() })

	const batchSize = 5000
	names := make([]PackageEntry, 0, batchSize)
	for _, p := range simple.Projects {
		names = append(names, PackageEntry{Name: p.Name})
		if len(names) == batchSize {
			if err := idx.UpsertBatch(names); err != nil {
				tb.Fatalf("UpsertBatch: %v", err)
			}
			names = names[:0]
		}
	}
	if err := idx.UpsertBatch(names); err != nil {
		tb.Fatalf("UpsertBatch: %v", err)
	}

	downloads := make([]PackageEntry, 0, batchSize)
	for _, r := range top.Rows {
		downloads = append(downloads, PackageEntry{Name: r.Project, Downloads: r.DownloadCount})
		if len(downloads) == batchSize {
			if _, err := idx.UpdateDownloadsBatch(downloads); err != nil {
				tb.Fatalf("UpdateDownloadsBatch: %v", err)
			}
			downloads = downloads[:0]
		}
	}
	if _, err := idx.UpdateDownloadsBatch(downloads); err != nil {
		tb.Fatalf("UpdateDownloadsBatch: %v", err)
	}
	return idx
}

// realQueries are what a visitor types, from one letter to a whole name, with
// limit 5 as the typeahead sends.
var realQueries = []string{"a", "p", "py", "pyt", "pydantic", "django", "numpy", "scikit learn", "typing_extensions"}

// cpuTime is the process's user plus system CPU time. Wall time on a busy
// machine measures the queue for a core as much as the query, so the benchmark
// reports CPU time beside it.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// BenchmarkSearchRealIndex times Search on the real index. Before the
// two-phase ranking, "p" took about 340 ms of wall time and 800 ms of CPU, and
// "py" about 150 ms and 350 ms; they now take about 5 ms and 3 ms of CPU.
func BenchmarkSearchRealIndex(b *testing.B) {
	idx := buildRealIndex(b)
	ctx := context.Background()
	for _, q := range realQueries {
		b.Run(q, func(b *testing.B) {
			start := cpuTime()
			for b.Loop() {
				if _, err := idx.Search(ctx, q, 5); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(cpuTime()-start)/float64(b.N), "cpu-ns/op")
		})
	}
}

// TestRealIndexShortPrefixesAreCheap fails if a one- or two-letter query goes
// back to joining and sorting every match, which costs hundreds of
// milliseconds on the real index. The bound is ten times what the ranking
// costs and under a sixth of what the old query cost, so only that regression
// crosses it.
func TestRealIndexShortPrefixesAreCheap(t *testing.T) {
	idx := buildRealIndex(t)
	ctx := context.Background()
	for _, q := range []string{"a", "p", "py"} {
		best := time.Hour
		for range 5 {
			start := time.Now()
			got, err := idx.Search(ctx, q, 5)
			if err != nil {
				t.Fatalf("Search(%q): %v", q, err)
			}
			if len(got) != 5 {
				t.Fatalf("Search(%q) returned %d rows, want 5", q, len(got))
			}
			best = min(best, time.Since(start))
		}
		if best > 50*time.Millisecond {
			t.Errorf("Search(%q) best of 5 took %v, want under 50ms", q, best)
		}
	}
}

// TestRealIndexDownloadsReachNamesWithSeparators runs the downloads sync on the
// real data: of the dataset's 15,000 rows, those PyPI registers with _ or .
// receive downloads, which exact and case-insensitive matching missed (412 rows,
// 408 of them with such a registered name).
func TestRealIndexDownloadsReachNamesWithSeparators(t *testing.T) {
	idx := buildRealIndex(t)
	for _, name := range []string{"pydantic_core", "prompt_toolkit", "ruamel.yaml", "zope.interface"} {
		e, ok, err := idx.Lookup(context.Background(), name)
		if err != nil || !ok {
			t.Fatalf("Lookup(%q): ok=%v err=%v", name, ok, err)
		}
		if e.Downloads == 0 {
			t.Errorf("%s has no downloads after the sync", name)
		}
	}
}

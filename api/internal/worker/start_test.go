package worker

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
)

// Responses PyPI and the top-packages dataset gave for these projects.
const (
	simpleIndexBody = `{"meta":{"api-version":"1.0"},"projects":[{"name":"requests"},{"name":"urllib3"},{"name":"flask"}]}`
	topPackagesBody = `{"rows":[{"project":"requests","download_count":1100000000},{"project":"urllib3","download_count":1050000000}]}`
	requestsJSON    = `{"info":{"name":"requests","summary":"Python HTTP for Humans."}}`
	urllib3JSON     = `{"info":{"name":"urllib3","summary":"HTTP library with thread-safe connection pooling, file post, and more."}}`
)

// rig is a Worker wired to a stub of its three upstreams, with the order of
// their requests recorded.
type rig struct {
	w     *Worker
	idx   *search.Index
	cache *cache.Cache
	// hits receives every request path in arrival order.
	hits chan string
	// popularCleared closes when the summary sync has deleted popular:50, the
	// last cache key it invalidates, which ends a full round.
	popularCleared chan struct{}
}

// popularSpy reports the end of a summary sync by closing done on the delete of
// popular:50, the last key the sync invalidates.
type popularSpy struct {
	cache.Cacher
	once sync.Once
	done chan struct{}
}

func (s *popularSpy) Delete(key string) error {
	err := s.Cacher.Delete(key)
	if key == "popular:50" {
		s.once.Do(func() { close(s.done) })
	}
	return err
}

// newRig starts stub upstreams that answer through serve. serve gets the request
// path and how many times that path has been requested, counting this one.
func newRig(t *testing.T, cfg Config, serve func(path string, n int, w http.ResponseWriter)) *rig {
	t.Helper()
	r := &rig{hits: make(chan string, 1000), popularCleared: make(chan struct{})}

	var mu sync.Mutex
	counts := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		counts[req.URL.Path]++
		n := counts[req.URL.Path]
		mu.Unlock()
		select {
		case r.hits <- req.URL.Path:
		default:
		}
		serve(req.URL.Path, n, w)
	}))
	t.Cleanup(srv.Close)

	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatalf("search.NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	cfg.SimpleAPIURL = srv.URL + "/simple/"
	cfg.TopPackagesURL = srv.URL + "/top-packages.json"
	r.idx, r.cache = idx, c
	spy := &popularSpy{Cacher: c, done: r.popularCleared}
	r.w = New(pypi.NewClient(pypi.WithBaseURL(srv.URL)), spy, idx, cfg)
	return r
}

// healthy answers the way the upstreams do when they are up.
func healthy(path string, _ int, w http.ResponseWriter) {
	switch path {
	case "/simple/":
		_, _ = w.Write([]byte(simpleIndexBody))
	case "/top-packages.json":
		_, _ = w.Write([]byte(topPackagesBody))
	case "/pypi/requests/json":
		_, _ = w.Write([]byte(requestsJSON))
	case "/pypi/urllib3/json":
		_, _ = w.Write([]byte(urllib3JSON))
	default:
		http.NotFound(w, nil)
	}
}

func (r *rig) take(t *testing.T) string {
	t.Helper()
	select {
	case p := <-r.hits:
		return p
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the next upstream request")
		return ""
	}
}

func (r *rig) drain() []string {
	var paths []string
	for {
		select {
		case p := <-r.hits:
			paths = append(paths, p)
		default:
			return paths
		}
	}
}

func (r *rig) waitRoundDone(t *testing.T) {
	t.Helper()
	select {
	case <-r.popularCleared:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the sync round to finish")
	}
}

// stop cancels the worker and fails if Wait does not return.
func stop(t *testing.T, w *Worker, cancel context.CancelFunc) {
	t.Helper()
	cancel()
	done := make(chan struct{})
	go func() { w.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Wait did not return after the context was cancelled")
	}
}

// A single failed answer from PyPI at boot must not leave search empty until the
// next IndexSyncEvery round: with the 6h default, one 503 then success used to
// leave search empty for 6h.
func TestStart_RetriesAFailedBootSync(t *testing.T) {
	r := newRig(t, Config{IndexSyncEvery: time.Hour, RetryBackoff: time.Millisecond}, func(path string, n int, w http.ResponseWriter) {
		if path == "/simple/" && n == 1 {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		healthy(path, n, w)
	})

	ctx, cancel := context.WithCancel(context.Background())
	r.w.Start(ctx)
	r.waitRoundDone(t)
	stop(t, r.w, cancel)

	wantOrder := []string{"/simple/", "/simple/", "/top-packages.json", "/pypi/requests/json", "/pypi/urllib3/json"}
	got := r.drain()
	// The two summary fetches run concurrently, so compare them as a set.
	if len(got) > 3 {
		slices.Sort(got[3:])
	}
	if !slices.Equal(got, wantOrder) {
		t.Errorf("upstream requests = %v, want %v", got, wantOrder)
	}
	results, err := r.idx.Search(t.Context(), "requests", 10)
	if err != nil || len(results) == 0 || results[0].Name != "requests" {
		t.Fatalf("Search(requests) = %v, %v; want requests first", results, err)
	}
	if results[0].Downloads != 1_100_000_000 {
		t.Errorf("requests downloads = %d, want 1100000000", results[0].Downloads)
	}
	if results[0].Summary != "Python HTTP for Humans." {
		t.Errorf("requests summary = %q, want %q", results[0].Summary, "Python HTTP for Humans.")
	}
}

// The first sync step to fail for good must not stop the steps after it.
func TestStart_GivesUpOnAStepAndRunsTheNext(t *testing.T) {
	r := newRig(t, Config{IndexSyncEvery: time.Hour, RetryBackoff: time.Millisecond, RetryAttempts: 3}, func(path string, n int, w http.ResponseWriter) {
		if path == "/top-packages.json" {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		healthy(path, n, w)
	})
	// Downloads synced in an earlier round, so the summary step has packages to fetch.
	if err := r.idx.UpsertBatch([]search.PackageEntry{{Name: "requests"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.idx.UpdateDownloadsBatch([]search.PackageEntry{{Name: "requests", Downloads: 1_100_000_000}}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.w.Start(ctx)
	r.waitRoundDone(t)
	stop(t, r.w, cancel)

	var topRequests int
	for _, p := range r.drain() {
		if p == "/top-packages.json" {
			topRequests++
		}
	}
	if topRequests != 3 {
		t.Errorf("top-packages requested %d times, want 3 (RetryAttempts)", topRequests)
	}
	entry, ok, err := r.idx.Lookup(t.Context(), "requests")
	if err != nil || !ok || entry.Summary != "Python HTTP for Humans." {
		t.Errorf("Lookup(requests) = %+v, %v, %v; want the summary written after the downloads step gave up", entry, ok, err)
	}
}

// logSpy reports each log line that contains marker on seen.
type logSpy struct {
	marker string
	seen   chan struct{}
}

func (l *logSpy) Write(p []byte) (int, error) {
	if strings.Contains(string(p), l.marker) {
		select {
		case l.seen <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

// Cancelling the context must end Start's goroutine even while it waits to retry.
func TestStart_StopsWhileWaitingToRetry(t *testing.T) {
	r := newRig(t, Config{IndexSyncEvery: time.Hour, RetryBackoff: time.Hour}, func(path string, _ int, w http.ResponseWriter) {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	})
	// The worker logs this line just before it starts waiting, so cancelling after
	// it is seen cancels a worker that waits, not one still inside the request.
	spy := &logSpy{marker: "retrying in", seen: make(chan struct{}, 1)}
	log.SetOutput(spy)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	ctx, cancel := context.WithCancel(context.Background())
	r.w.Start(ctx)
	select {
	case <-spy.seen:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker never logged that it was waiting to retry")
	}
	stop(t, r.w, cancel)
}

// Rounds repeat every IndexSyncEvery, each in the order index, downloads, summaries.
func TestStart_RunsRoundsOnTheInterval(t *testing.T) {
	// A summary read a nanosecond ago counts as aged, so every round reads again.
	r := newRig(t, Config{IndexSyncEvery: 5 * time.Millisecond, RetryBackoff: time.Millisecond, SummaryRefresh: time.Nanosecond}, func(path string, n int, w http.ResponseWriter) {
		healthy(path, n, w)
	})

	ctx, cancel := context.WithCancel(context.Background())
	r.w.Start(ctx)

	// urllib3 is fetched with requests, in no fixed order, so key each round on
	// its first summary request.
	var got []string
	for len(got) < 12 {
		if p := r.take(t); p != "/pypi/urllib3/json" {
			got = append(got, p)
		}
	}
	stop(t, r.w, cancel)

	round := []string{"/simple/", "/top-packages.json", "/pypi/requests/json"}
	for i, p := range got {
		if want := round[i%len(round)]; p != want {
			t.Fatalf("request %d = %q, want %q (requests: %v)", i, p, want, got)
		}
	}
}

func seedTopPackages(t *testing.T, idx *search.Index) {
	t.Helper()
	if err := idx.UpsertBatch([]search.PackageEntry{{Name: "requests"}, {Name: "urllib3"}, {Name: "flask"}}); err != nil {
		t.Fatal(err)
	}
	_, err := idx.UpdateDownloadsBatch([]search.PackageEntry{
		{Name: "requests", Downloads: 1_100_000_000},
		{Name: "urllib3", Downloads: 1_050_000_000},
		{Name: "flask", Downloads: 200_000_000},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func cached(t *testing.T, c *cache.Cache, key string) bool {
	t.Helper()
	data, _, err := c.Get(key, time.Hour)
	if err != nil {
		t.Fatalf("cache.Get(%q): %v", key, err)
	}
	return data != nil
}

func TestSyncTopSummaries_WritesSummariesAndClearsThePopularCache(t *testing.T) {
	r := newRig(t, Config{}, healthy)
	seedTopPackages(t, r.idx)
	for _, key := range []string{"popular:1", "popular:50", "popular:51", "pkg:requests"} {
		if err := r.cache.Set(key, []byte("cached"), time.Hour); err != nil {
			t.Fatal(err)
		}
	}

	if err := r.w.SyncTopSummaries(context.Background(), 2); err != nil {
		t.Fatalf("SyncTopSummaries: %v", err)
	}

	for name, want := range map[string]string{
		"requests": "Python HTTP for Humans.",
		"urllib3":  "HTTP library with thread-safe connection pooling, file post, and more.",
		"flask":    "", // third by downloads, outside topN 2
	} {
		entry, ok, err := r.idx.Lookup(t.Context(), name)
		if err != nil || !ok || entry.Summary != want {
			t.Errorf("Lookup(%q) = %+v, %v, %v; want summary %q", name, entry, ok, err, want)
		}
	}
	// The summary is searchable too, not only stored.
	if found, err := r.idx.Search(t.Context(), "humans", 5); err != nil || len(found) != 1 || found[0].Name != "requests" {
		t.Errorf("Search(humans) = %v, %v; want requests", found, err)
	}
	for key, want := range map[string]bool{"popular:1": false, "popular:50": false, "popular:51": true, "pkg:requests": true} {
		if got := cached(t, r.cache, key); got != want {
			t.Errorf("cache has %q = %v, want %v", key, got, want)
		}
	}
}

func TestSyncTopSummaries_KeepsGoingWhenOnePackageFails(t *testing.T) {
	r := newRig(t, Config{}, func(path string, n int, w http.ResponseWriter) {
		if path == "/pypi/urllib3/json" {
			http.NotFound(w, nil)
			return
		}
		healthy(path, n, w)
	})
	seedTopPackages(t, r.idx)

	if err := r.w.SyncTopSummaries(context.Background(), 2); err != nil {
		t.Fatalf("SyncTopSummaries: %v", err)
	}
	for name, want := range map[string]string{"requests": "Python HTTP for Humans.", "urllib3": ""} {
		if entry, _, _ := r.idx.Lookup(t.Context(), name); entry.Summary != want {
			t.Errorf("%s summary = %q, want %q", name, entry.Summary, want)
		}
	}
}

// When PyPI is unreachable every fetch fails; that is an error the caller can
// retry, and the popular cache keeps its entries rather than being rebuilt from
// summaries that were never written.
func TestSyncTopSummaries_ReportsWhenEveryFetchFails(t *testing.T) {
	r := newRig(t, Config{}, func(path string, _ int, w http.ResponseWriter) {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	})
	seedTopPackages(t, r.idx)
	if err := r.cache.Set("popular:12", []byte("cached"), time.Hour); err != nil {
		t.Fatal(err)
	}

	if err := r.w.SyncTopSummaries(context.Background(), 2); err == nil {
		t.Fatal("SyncTopSummaries returned nil, want an error when every fetch failed")
	}
	if !cached(t, r.cache, "popular:12") {
		t.Error("popular:12 was invalidated although no summary was written")
	}
}

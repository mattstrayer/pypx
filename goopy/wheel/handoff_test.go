package wheel

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// handoffRun weighs and then fetches one wheel the way a docs request does, and
// reports what each server saw.
type handoffRun struct {
	pypiRequests int
	tailRequests int
	contents     *WheelContents
}

func weighThenFetch(t *testing.T, data []byte, handoff *Handoff, fetches int) handoffRun {
	t.Helper()
	files := newRangeFetchServer(t, data, false)
	pypi := newPyPIServer(t, "bigpkg", "1.0", files.URL+"/bigpkg.whl", int64(len(data)))
	t.Cleanup(pypi.Close)
	var pypiRequests atomic.Int32
	counted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pypiRequests.Add(1)
		pypi.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(counted.Close)

	newSource := func() *Source {
		return &Source{HTTPClient: counted.Client(), MaxSize: DefaultMaxSize, MaxRangeSize: DefaultMaxRangeSize, BaseURL: counted.URL, Handoff: handoff}
	}
	if _, err := newSource().Weigh(context.Background(), "bigpkg", "1.0"); err != nil {
		t.Fatal(err)
	}
	var contents *WheelContents
	for range fetches {
		var err error
		if contents, err = newSource().Fetch(context.Background(), "bigpkg", "1.0"); err != nil {
			t.Fatal(err)
		}
	}

	files.mu.Lock()
	defer files.mu.Unlock()
	tails := 0
	for _, r := range files.requests {
		if strings.HasSuffix(r, fmt.Sprintf("-%d", len(data)-1)) {
			tails++
		}
	}
	return handoffRun{pypiRequests: int(pypiRequests.Load()), tailRequests: tails, contents: contents}
}

// TestWeighThenFetch_ReadsTheReleaseAndTailOnce is the goopy-speed intent for item 4:
// weighing and fetching one release read its listing and its zip directory once.
func TestWeighThenFetch_ReadsTheReleaseAndTailOnce(t *testing.T) {
	data, _ := interleavedWheel(t, 4, 2*1024*1024)

	separate := weighThenFetch(t, data, nil, 1)
	if separate.pypiRequests != 2 || separate.tailRequests != 2 {
		t.Fatalf("without a handoff: %d PyPI requests and %d tail requests, want 2 and 2", separate.pypiRequests, separate.tailRequests)
	}

	shared := weighThenFetch(t, data, NewHandoff(), 1)
	if shared.pypiRequests != 1 || shared.tailRequests != 1 {
		t.Errorf("with a handoff: %d PyPI requests and %d tail requests, want 1 and 1", shared.pypiRequests, shared.tailRequests)
	}
	if len(shared.contents.Files) != len(separate.contents.Files) {
		t.Fatalf("with a handoff the fetch has %d files, want %d", len(shared.contents.Files), len(separate.contents.Files))
	}
	for name, want := range separate.contents.Files {
		if string(shared.contents.Files[name]) != string(want) {
			t.Errorf("%s differs when the fetch starts from the weighing's tail", name)
		}
	}
	if !slices.Equal(shared.contents.TopLevelPkgs, separate.contents.TopLevelPkgs) || shared.contents.Version != separate.contents.Version {
		t.Errorf("with a handoff: top-level %v at %q, want %v at %q", shared.contents.TopLevelPkgs, shared.contents.Version, separate.contents.TopLevelPkgs, separate.contents.Version)
	}
}

// TestWeighThenFetch_AFetchTakesWhatAWeighLeft checks a handoff serves one Fetch, so a
// later fetch of the same release reads PyPI for itself.
func TestWeighThenFetch_AFetchTakesWhatAWeighLeft(t *testing.T) {
	data, _ := interleavedWheel(t, 4, 2*1024*1024)
	run := weighThenFetch(t, data, NewHandoff(), 2)
	if run.pypiRequests != 2 || run.tailRequests != 2 {
		t.Errorf("weigh then two fetches: %d PyPI requests and %d tail requests, want 2 and 2", run.pypiRequests, run.tailRequests)
	}
}

func TestHandoff_ExpiresAndHoldsFew(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := NewHandoff()
	h.now = func() time.Time { return now }
	rel := release{resolved: "1.0"}

	h.put("a", rel, nil)
	now = now.Add(handoffTTL - time.Second)
	if _, ok := h.take("a"); !ok {
		t.Error("an entry just inside its lifetime was gone")
	}

	h.put("a", rel, nil)
	now = now.Add(handoffTTL + time.Second)
	if _, ok := h.take("a"); ok {
		t.Error("an entry past its lifetime was served")
	}

	for i := range handoffMax + 1 {
		h.put(fmt.Sprint("k", i), rel, nil)
	}
	if _, ok := h.take("k0"); ok {
		t.Error("the oldest entry was kept beyond the limit")
	}
	for i := 1; i <= handoffMax; i++ {
		if _, ok := h.take(fmt.Sprint("k", i)); !ok {
			t.Errorf("entry k%d was dropped within the limit", i)
		}
	}

	h.put("same", release{resolved: "1"}, nil)
	h.put("same", release{resolved: "2"}, nil)
	if e, ok := h.take("same"); !ok || e.release.resolved != "2" {
		t.Errorf("a repeated key serves %v, want its latest entry", e.release)
	}
	if _, ok := h.take("same"); ok {
		t.Error("a repeated key left a second entry")
	}
}

func TestOpenHTTPReaderAt_SeedForAnotherFileIsIgnored(t *testing.T) {
	data := []byte(strings.Repeat("0123456789", 1000))
	rs := newRangeServer(t, data, true)
	size := int64(len(data))
	first, err := newHTTPReaderAt(context.Background(), rs.Client(), rs.URL, size)
	if err != nil {
		t.Fatal(err)
	}
	seed := first.seed()
	if seed == nil {
		t.Fatal("a reader of a small file has no seed")
	}

	before, _, _, _ := rs.stats()
	same, err := openHTTPReaderAt(context.Background(), rs.Client(), rs.URL, size, seed)
	if err != nil {
		t.Fatal(err)
	}
	if after, _, _, _ := rs.stats(); after != before {
		t.Errorf("a seeded reader made %d requests, want none", after-before)
	}
	buf := make([]byte, 20)
	if _, err := same.ReadAt(buf, size-20); err != nil || string(buf) != string(data[size-20:]) {
		t.Errorf("seeded read = %q, %v", buf, err)
	}

	other, err := openHTTPReaderAt(context.Background(), rs.Client(), rs.URL+"/other", size, seed)
	if err != nil {
		t.Fatal(err)
	}
	if after, _, _, _ := rs.stats(); after != before+1 {
		t.Errorf("a reader seeded from another URL made %d requests, want its own tail", after-before)
	}
	_ = other
}

func TestRangeSeed_DropsWhatIsMoreThanATail(t *testing.T) {
	r := &httpReaderAt{blocks: map[int64][]byte{}}
	for b := range int64(handoffMaxSeedBytes/rangeBlockSize + 1) {
		r.blocks[b] = make([]byte, rangeBlockSize)
	}
	if r.seed() != nil {
		t.Error("a reader holding more than the limit still seeds")
	}
}

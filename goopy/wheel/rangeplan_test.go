package wheel

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// wheelPart is one entry of a wheel built in a chosen order.
type wheelPart struct {
	name string
	body string
	// stored entries are not deflated, like the binaries in a wheel.
	stored bool
}

// buildOrderedWheel writes parts in order, so the test chooses what sits between
// which sources. A prefix goes before the archive, as a self-extracting stub does,
// which leaves every offset in the archive relative to where the archive begins.
func buildOrderedWheel(t *testing.T, prefix []byte, parts []wheelPart) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, p := range parts {
		method := zip.Deflate
		if p.stored {
			method = zip.Store
		}
		f, err := w.CreateHeader(&zip.FileHeader{Name: p.name, Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(p.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return append(slices.Clone(prefix), buf.Bytes()...)
}

// interleavedWheel is a compiled-extension wheel: groups of Python sources with a
// binary of binarySize bytes after each group, as numpy and scipy lay out theirs.
// It returns the wheel and the names of the sources it holds.
func interleavedWheel(t *testing.T, groups, binarySize int) ([]byte, []string) {
	t.Helper()
	var parts []wheelPart
	var names []string
	for g := range groups {
		for m := range 3 {
			name := fmt.Sprintf("bigpkg/g%d/m%d.py", g, m)
			names = append(names, name)
			parts = append(parts, wheelPart{name: name, body: randomText(int64(g*10+m), 20*1024)})
		}
		parts = append(parts, wheelPart{
			name:   fmt.Sprintf("bigpkg/g%d/_native.so", g),
			body:   randomText(int64(100+g), binarySize),
			stored: true,
		})
	}
	parts = append(parts, wheelPart{name: "bigpkg-1.0.dist-info/top_level.txt", body: "bigpkg\n"})
	return buildOrderedWheel(t, nil, parts), names
}

func openArchive(t *testing.T, data []byte) *zip.Reader {
	t.Helper()
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestReadCentralDirectory_OffsetsMatchTheStandardReader is the safety of the read
// plan: a header offset that is wrong would plan a fetch of the wrong bytes.
func TestReadCentralDirectory_OffsetsMatchTheStandardReader(t *testing.T) {
	parts := []wheelPart{
		{name: "pkg/__init__.py", body: "\"\"\"Doc.\"\"\"\n"},
		{name: "pkg/_core.so", body: randomText(1, 300*1024), stored: true},
		{name: "pkg/mod.py", body: strings.Repeat("def f(): pass\n", 500)},
		{name: "pkg-1.0.dist-info/top_level.txt", body: "pkg\n"},
	}
	for name, prefix := range map[string][]byte{
		"plain archive":                nil,
		"bytes before the archive":     bytes.Repeat([]byte("stub"), 1000),
		"two bytes before the archive": []byte("MZ"),
	} {
		t.Run(name, func(t *testing.T) {
			data := buildOrderedWheel(t, prefix, parts)
			r := openArchive(t, data)
			offsets, dirStart, err := readCentralDirectory(bytes.NewReader(data), int64(len(data)), r.File)
			if err != nil {
				t.Fatal(err)
			}
			if len(offsets) != len(r.File) {
				t.Fatalf("%d offsets, want %d", len(offsets), len(r.File))
			}
			for i, f := range r.File {
				// The entry's data starts after its local header, which holds the
				// name and an extra field of its own, so the header is below it.
				dataAt, err := f.DataOffset()
				if err != nil {
					t.Fatal(err)
				}
				if got, want := dataAt-offsets[i], int64(30+len(f.Name)); got != want {
					t.Errorf("%s: data starts %d bytes after the header at %d, want %d", f.Name, got, offsets[i], want)
				}
				if got := data[offsets[i] : offsets[i]+4]; !bytes.Equal(got, []byte{'P', 'K', 3, 4}) {
					t.Errorf("%s: header offset %d does not hold a local header: % x", f.Name, offsets[i], got)
				}
			}
			if got := data[dirStart : dirStart+4]; !bytes.Equal(got, []byte{'P', 'K', 1, 2}) {
				t.Errorf("directory offset %d does not hold a central record: % x", dirStart, got)
			}
		})
	}
}

// TestReadCentralDirectory_Zip64IsNotPlanned checks that an archive that needs zip64
// records is left to archive/zip rather than planned from offsets that may be wrong.
func TestReadCentralDirectory_Zip64IsNotPlanned(t *testing.T) {
	// More entries than a 16-bit count holds makes the writer emit zip64 records.
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for i := range 1<<16 + 1 {
		if _, err := w.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("p/%d.py", i), Method: zip.Store}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r := openArchive(t, buf.Bytes())
	if len(r.File) != 1<<16+1 {
		t.Fatalf("archive/zip reads %d entries, want %d", len(r.File), 1<<16+1)
	}
	_, _, err := readCentralDirectory(bytes.NewReader(buf.Bytes()), int64(buf.Len()), r.File)
	if !errors.Is(err, errNoPlan) {
		t.Fatalf("readCentralDirectory = %v, want errNoPlan", err)
	}
}

func TestReadCentralDirectory_DamagedArchivesAreNotPlanned(t *testing.T) {
	data := buildOrderedWheel(t, nil, []wheelPart{{name: "pkg/a.py", body: "x = 1\n"}})
	r := openArchive(t, data)
	_, dirStart, err := readCentralDirectory(bytes.NewReader(data), int64(len(data)), r.File)
	if err != nil {
		t.Fatal(err)
	}

	cases := map[string]func([]byte){
		"directory signature wrong": func(b []byte) { b[dirStart] = 'X' },
		"entry count too high":      func(b []byte) { binary.LittleEndian.PutUint16(b[len(b)-12:], 9) },
		"no end record":             func(b []byte) { b[len(b)-22] = 'X' },
		"name differs":              func(b []byte) { b[dirStart+centralLen] = 'X' },
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			b := slices.Clone(data)
			damage(b)
			if _, _, err := readCentralDirectory(bytes.NewReader(b), int64(len(b)), r.File); !errors.Is(err, errNoPlan) {
				t.Fatalf("readCentralDirectory = %v, want errNoPlan", err)
			}
		})
	}
}

// TestMergeRegions pins when one request spans two wanted entries and when it does
// not. Numbers are bytes of a wheel; the gap limit is planMaxGap (262144).
func TestMergeRegions(t *testing.T) {
	const kib = 1024
	cases := []struct {
		name      string
		regions   []span
		gapBudget int64
		heldFrom  int64
		want      []span
	}{
		{
			name:      "neighbours join",
			regions:   []span{{0, 100}, {100, 300}},
			gapBudget: 1 << 20,
			heldFrom:  1 << 30,
			want:      []span{{0, 300}},
		},
		{
			name:      "a gap up to the limit is spanned",
			regions:   []span{{0, 100}, {100 + 256*kib, 100 + 256*kib + 50}},
			gapBudget: 1 << 20,
			heldFrom:  1 << 30,
			want:      []span{{0, 100 + 256*kib + 50}},
		},
		{
			name:      "a gap past the limit is not",
			regions:   []span{{0, 100}, {101 + 256*kib, 200 + 256*kib}},
			gapBudget: 1 << 20,
			heldFrom:  1 << 30,
			want:      []span{{0, 100}, {101 + 256*kib, 200 + 256*kib}},
		},
		{
			name:      "spanned gaps spend the budget",
			regions:   []span{{0, 10}, {30010, 30020}, {60020, 60030}},
			gapBudget: 30000,
			heldFrom:  1 << 30,
			want:      []span{{0, 30020}, {60020, 60030}},
		},
		{
			name:      "nothing after the held tail is fetched",
			regions:   []span{{0, 100}, {500, 700}, {2000, 3000}},
			gapBudget: 1 << 20,
			heldFrom:  600,
			want:      []span{{0, 600}},
		},
		{
			name:      "a region wholly in the held tail is dropped",
			regions:   []span{{0, 100}, {1000, 1100}},
			gapBudget: 0,
			heldFrom:  1000,
			want:      []span{{0, 100}},
		},
		{
			name:      "a long span splits into requests of at most planMaxRequest",
			regions:   []span{{0, 9 * 1024 * kib}},
			gapBudget: 0,
			heldFrom:  1 << 40,
			want:      []span{{0, 4096 * kib}, {4096 * kib, 8192 * kib}, {8192 * kib, 9216 * kib}},
		},
		{
			name:      "no regions, no requests",
			gapBudget: 1 << 20,
			heldFrom:  1 << 30,
			want:      nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mergeRegions(c.regions, c.gapBudget, c.heldFrom)
			if !slices.Equal(got, c.want) {
				t.Errorf("mergeRegions = %v, want %v", got, c.want)
			}
		})
	}
}

// TestPlanRanges_LeavesOutBinariesBetweenSources is the goopy-speed intent: sources
// that sit between binaries are fetched as themselves, not as a read-ahead
// through the binaries.
func TestPlanRanges_LeavesOutBinariesBetweenSources(t *testing.T) {
	const binary = 2 * 1024 * 1024
	data, names := interleavedWheel(t, 4, binary)
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planRanges(bytes.NewReader(data), int64(len(data)), int64(len(data)), r)
	if err != nil {
		t.Fatal(err)
	}

	// Every wanted entry lies inside the spans.
	covered := func(at, n int64) bool {
		for _, s := range plan.spans {
			if at >= s.start && at+n <= s.end {
				return true
			}
		}
		return false
	}
	var wanted int64
	for i, f := range r.File {
		if !slices.Contains(names, f.Name) && f.Name != "bigpkg-1.0.dist-info/top_level.txt" {
			if plan.starts[i] >= 0 {
				t.Errorf("%s is planned, want it left out", f.Name)
			}
			continue
		}
		dataAt, err := f.DataOffset()
		if err != nil {
			t.Fatal(err)
		}
		if plan.starts[i] < 0 || plan.starts[i] > dataAt {
			t.Errorf("%s: plan starts at %d, want at or before its data at %d", f.Name, plan.starts[i], dataAt)
			continue
		}
		if n := int64(f.CompressedSize64); !covered(dataAt, n) {
			t.Errorf("%s: its %d bytes at %d are in no span %v", f.Name, n, dataAt, plan.spans)
		}
		wanted += int64(f.CompressedSize64)
	}

	// Four binaries of 2 MiB lie between the groups; the plan holds none of them.
	if limit := wanted + 4096; plan.bytes > limit {
		t.Errorf("plan is %d bytes for %d bytes of sources, want at most %d: it reaches into the binaries", plan.bytes, wanted, limit)
	}
	if !plan.monotonic {
		t.Error("plan is not monotonic, but the wheel stores entries in directory order")
	}
	if len(plan.spans) != 5 {
		t.Errorf("spans = %v, want one for each of the 4 groups of sources and one for top_level.txt", plan.spans)
	}
}

// extractPyFiles reads only the first top_level.txt of a wheel, so the plan does
// not fetch the others: a wheel can hold one per metadata directory.
func TestPlanRanges_ReadsOnlyTheFirstTopLevelTxt(t *testing.T) {
	data := buildOrderedWheel(t, nil, []wheelPart{
		{name: "pkg/__init__.py", body: "x = 1\n"},
		{name: "a-1.0.dist-info/top_level.txt", body: "pkg\n"},
		{name: "b-1.0.dist-info/top_level.txt", body: "other\n"},
		{name: "c-1.0.dist-info/top_level.txt", body: "more\n"},
	})
	r := openArchive(t, data)
	plan, err := planRanges(bytes.NewReader(data), int64(len(data)), int64(len(data)), r)
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range r.File {
		wantPlanned := f.Name != "b-1.0.dist-info/top_level.txt" && f.Name != "c-1.0.dist-info/top_level.txt"
		if planned := plan.starts[i] >= 0; planned != wantPlanned {
			t.Errorf("%s planned = %v, want %v", f.Name, planned, wantPlanned)
		}
	}
}

func TestPlanRanges_RefusesWhatCannotFit(t *testing.T) {
	data := buildOrderedWheel(t, nil, []wheelPart{
		{name: "pkg/a.py", body: randomText(1, 300*1024)},
		{name: "pkg-1.0.dist-info/top_level.txt", body: "pkg\n"},
	})
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("directory of another archive", func(t *testing.T) {
		other := buildOrderedWheel(t, nil, []wheelPart{{name: "other/b.py", body: "y = 2\n"}})
		_, err := planRanges(bytes.NewReader(other), int64(len(other)), int64(len(other)), r)
		if !errors.Is(err, errNoPlan) {
			t.Fatalf("planRanges = %v, want errNoPlan", err)
		}
	})

	t.Run("wanted bytes beyond the decompression budget", func(t *testing.T) {
		// Eight stored entries of 30 MiB hold more than any extraction may inflate.
		sp := &sparseArchive{}
		w := zip.NewWriter(sp)
		const entry = 30 * 1024 * 1024
		for i := range 8 {
			f, err := w.CreateRaw(&zip.FileHeader{
				Name: fmt.Sprintf("pkg/m%d.py", i), Method: zip.Store,
				CompressedSize64: entry, UncompressedSize64: entry,
			})
			if err != nil {
				t.Fatal(err)
			}
			sp.skip(f, entry)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		br, err := zip.NewReader(sp, sp.size)
		if err != nil {
			t.Fatal(err)
		}
		_, err = planRanges(sp, sp.size, sp.size, br)
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("planRanges = %v, want ErrTooLarge", err)
		}
	})
}

// sparseArchive is a zip archive written without keeping its entries' data: reads
// of that data return zeros. It stands for archives too large to build in a test.
type sparseArchive struct {
	size int64
	kept []sparseSegment
	data bool // the next writes are entry data
}

type sparseSegment struct {
	off  int64
	body []byte
}

func (s *sparseArchive) Write(p []byte) (int, error) {
	if !s.data {
		s.kept = append(s.kept, sparseSegment{s.size, slices.Clone(p)})
	}
	s.size += int64(len(p))
	return len(p), nil
}

// skip writes n bytes of entry data to f without keeping them.
func (s *sparseArchive) skip(f io.Writer, n int64) {
	s.data = true
	defer func() { s.data = false }()
	_, _ = io.CopyN(f, zeroReader{}, n)
}

func (s *sparseArchive) ReadAt(p []byte, off int64) (int, error) {
	if off >= s.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), s.size-off))
	clear(p[:n])
	for _, seg := range s.kept {
		lo, hi := max(off, seg.off), min(off+int64(n), seg.off+int64(len(seg.body)))
		if lo < hi {
			copy(p[lo-off:hi-off], seg.body[lo-seg.off:hi-seg.off])
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// rangeFetchServer serves a wheel by range requests and records how many are in
// flight together. With wait set, each request except the one for the archive's tail
// holds until a second is in flight, so a reader that sends them one at a time
// shows as a single request in flight.
type rangeFetchServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
	bytes    int64
	inflight atomic.Int32
	maxSeen  atomic.Int32
	met      chan struct{}
	metOnce  sync.Once
}

func newRangeFetchServer(t *testing.T, data []byte, wait bool) *rangeFetchServer {
	t.Helper()
	s := &rangeFetchServer{met: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, r.Header.Get("Range"))
		s.mu.Unlock()
		n := s.inflight.Add(1)
		defer s.inflight.Add(-1)
		for {
			old := s.maxSeen.Load()
			if n <= old || s.maxSeen.CompareAndSwap(old, n) {
				break
			}
		}
		if n >= 2 {
			s.metOnce.Do(func() { close(s.met) })
		}
		// The tail request opens the archive alone; the planned ones follow.
		if wait && !strings.HasSuffix(r.Header.Get("Range"), fmt.Sprintf("-%d", len(data)-1)) {
			select {
			case <-s.met:
			case <-time.After(3 * time.Second):
			}
		}
		cw := &countWriter{ResponseWriter: w, rs: &rangeServer{}}
		http.ServeContent(cw, r, "x.whl", time.Time{}, bytes.NewReader(data))
		s.mu.Lock()
		s.bytes += cw.rs.bytes
		s.mu.Unlock()
	}))
	t.Cleanup(s.Close)
	return s
}

func fetchFrom(t *testing.T, ctx context.Context, url string, size int64) (*WheelContents, error) {
	t.Helper()
	pypi := newPyPIServer(t, "bigpkg", "1.0", url+"/bigpkg.whl", size)
	t.Cleanup(pypi.Close)
	src := &Source{HTTPClient: pypi.Client(), MaxSize: 1024, MaxRangeSize: DefaultMaxRangeSize, BaseURL: pypi.URL}
	return src.Fetch(ctx, "bigpkg", "1.0")
}

// TestFetch_SourcesBetweenBinariesAreFetchedInParallel is the goopy-speed intent for
// ranged reads: a wheel with sources between binaries costs the sources, in
// requests that run together.
func TestFetch_SourcesBetweenBinariesAreFetchedInParallel(t *testing.T) {
	const binary = 2 * 1024 * 1024
	data, names := interleavedWheel(t, 4, binary)
	if len(data) <= rangeThreshold {
		t.Fatalf("test wheel is %d bytes, must exceed the %d byte threshold", len(data), rangeThreshold)
	}
	srv := newRangeFetchServer(t, data, true)

	contents, err := fetchFrom(t, context.Background(), srv.URL, int64(len(data)))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(contents.Files) != len(names) {
		t.Errorf("Files = %d, want %d", len(contents.Files), len(names))
	}
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var wanted int64
	for _, f := range r.File {
		if !strings.HasSuffix(f.Name, ".py") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		_, _ = got.ReadFrom(rc)
		_ = rc.Close()
		if !bytes.Equal(contents.Files[f.Name], got.Bytes()) {
			t.Errorf("%s differs from the archive's", f.Name)
		}
		wanted += int64(f.CompressedSize64)
	}
	if !slices.Equal(contents.TopLevelPkgs, []string{"bigpkg"}) {
		t.Errorf("TopLevelPkgs = %v, want [bigpkg]", contents.TopLevelPkgs)
	}

	srv.mu.Lock()
	served, requests := srv.bytes, slices.Clone(srv.requests)
	srv.mu.Unlock()
	// The tail is fetched once, rounded out to a block, and the sources with a few
	// kilobytes of headers; the 8 MiB of binaries are not.
	if limit := rangeTailSize + rangeBlockSize + wanted + 16*1024; served > limit {
		t.Errorf("transferred %d bytes, want at most %d (the tail and %d bytes of sources): %v", served, limit, wanted, requests)
	}
	if got := srv.maxSeen.Load(); got < 2 {
		t.Errorf("at most %d request in flight, want planned ranges fetched together: %v", got, requests)
	}
}

// TestFetch_RangeResultMatchesWholeDownload checks the plan changes how a wheel is
// read and not what it yields.
func TestFetch_RangeResultMatchesWholeDownload(t *testing.T) {
	data, _ := interleavedWheel(t, 6, 1024*1024+512*1024)
	srv := newRangeFetchServer(t, data, false)
	ranged, err := fetchFrom(t, context.Background(), srv.URL, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	whole, err := extractBytes(data, "bigpkg")
	if err != nil {
		t.Fatal(err)
	}
	if len(ranged.Files) != len(whole.Files) {
		t.Fatalf("ranged read has %d files, whole read %d", len(ranged.Files), len(whole.Files))
	}
	for name, want := range whole.Files {
		if !bytes.Equal(ranged.Files[name], want) {
			t.Errorf("%s differs between a ranged read and a whole read", name)
		}
	}
	if !slices.Equal(ranged.TopLevelPkgs, whole.TopLevelPkgs) {
		t.Errorf("TopLevelPkgs = %v, want %v", ranged.TopLevelPkgs, whole.TopLevelPkgs)
	}
}

func TestHTTPReaderAt_ReleaseBeforeDropsPassedChunks(t *testing.T) {
	data := []byte(strings.Repeat("0123456789", 100))
	rs := newRangeServer(t, data, true)
	ra, err := newHTTPReaderAt(context.Background(), rs.Client(), rs.URL, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := ra.prefetch([]span{{0, 100}, {200, 300}, {500, 600}}); err != nil {
		t.Fatal(err)
	}
	ra.releaseBefore(300)
	ra.mu.Lock()
	got := len(ra.chunks)
	ra.mu.Unlock()
	if got != 1 {
		t.Fatalf("%d chunks held after releasing those that end by 300, want the 1 from 500", got)
	}
	// A read in a released range still returns the bytes, from the block cache.
	buf := make([]byte, 10)
	if _, err := ra.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "0123456789" {
		t.Errorf("read after release = %q", buf)
	}
}

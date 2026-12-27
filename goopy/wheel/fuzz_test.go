package wheel

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pypx/goopy/internal/racebuild"
)

// The fuzz targets run arbitrary bytes through the readers of the archives that
// anyone can publish. The engine finds crashes by itself. Time and allocation need
// oracles, because a reader that takes a minute or a gigabyte on a small archive has
// the same effect on the API process. An archive of 100 KB can legitimately inflate to
// the 200 MiB the readers allow before they refuse it, so the allocation limit is
// that budget several times over and not a ratio to the input.
const (
	fuzzMaxTime  = 10 * time.Second * racebuild.Slowdown
	fuzzMaxAlloc = 2 << 30
)

func checkFuzzBounds(t *testing.T, size int, f func()) {
	t.Helper()
	alloc, took := measure(f)
	if took > fuzzMaxTime || alloc > fuzzMaxAlloc {
		t.Errorf("took %v and allocated %d MiB for %d bytes, want at most %v and %d MiB", took, alloc>>20, size, fuzzMaxTime, uint64(fuzzMaxAlloc)>>20)
	}
}

func zipSeeds(f *testing.F) {
	seed := func(add func(w *zip.Writer)) {
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		add(w)
		_ = w.Close()
		f.Add(buf.Bytes())
	}
	file := func(w *zip.Writer, name, body string) {
		fw, _ := w.Create(name)
		_, _ = fw.Write([]byte(body))
	}
	seed(func(w *zip.Writer) {
		file(w, "pkg/__init__.py", "x = 1\n")
		file(w, "pkg/core.pyi", "def f() -> int: ...\n")
		file(w, "pkg-1.0.dist-info/top_level.txt", "pkg\n")
	})
	seed(func(w *zip.Writer) {
		file(w, "six.py", "")
		file(w, "p-1.0.dist-info/top_level.txt", strings.Repeat("a\n", 500))
		file(w, "p-1.0.dist-info/top_level.txt", "six\n")
	})
	seed(func(w *zip.Writer) {
		for i := range 300 {
			file(w, fmt.Sprintf("d%d/__init__.py", i), "")
		}
		file(w, strings.Repeat("a/", 40)+"m.py", "")
		file(w, strings.Repeat("b", 2000)+".py", "")
	})
	seed(func(w *zip.Writer) {})
	f.Add([]byte("PK\x05\x06" + strings.Repeat("\x00", 18)))
}

// FuzzZipArchives reads the bytes as a wheel and as a zip sdist.
func FuzzZipArchives(f *testing.F) {
	zipSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		checkFuzzBounds(t, len(data), func() {
			_, _ = extractBytes(data, "pkg")
			c := &sdistCollector{files: map[string][]byte{}, topLevel: map[string][]byte{}}
			if readZip(data, c) == nil {
				_, _ = c.contents("pkg")
			}
		})
	})
}

// FuzzSdistTarGz reads the bytes as a .tar.gz sdist.
func FuzzSdistTarGz(f *testing.F) {
	for _, entries := range [][]tarEntry{
		{reg("p-1/pkg/__init__.py", "x = 1\n"), reg("p-1/pkg/a.pyi", "y: int\n"), reg("p-1/pkg.egg-info/top_level.txt", "pkg\n")},
		{reg("p-1/src/pkg/__init__.py", ""), reg("p-1/setup.py", ""), reg("p-1/tests/test_a.py", "")},
		{reg(strings.Repeat("a/", 40)+"m.py", ""), reg("p-1/pkg/__init__.py", "")},
		{reg("p-1/pkg/l", ""), {name: "p-1/pkg/__init__.py", typ: tar.TypeSymlink, link: "/etc/passwd"}},
	} {
		f.Add(buildTarGz(f, entries))
	}
	f.Add([]byte{0x1f, 0x8b, 0x08})
	f.Fuzz(func(t *testing.T, data []byte) {
		checkFuzzBounds(t, len(data), func() {
			c := &sdistCollector{files: map[string][]byte{}, topLevel: map[string][]byte{}}
			if readTarGz(bytes.NewReader(data), DefaultMaxSize, c) == nil {
				_, _ = c.contents("pkg")
			}
		})
	})
}

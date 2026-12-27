package wheel

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pypx/goopy/internal/racebuild"
)

// Wheels and sdists are published by anyone, and the readers run on them in the API
// process. These tests build the archives that cost most to read: they bound what
// each one costs in heap and time.

// measure runs f and returns the heap it allocated in total and how long it took.
func measure(f func()) (alloc uint64, took time.Duration) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	f()
	took = time.Since(start)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, took
}

// addDeflated writes an entry from content compressed once, so a test can repeat a
// large entry thousands of times without compressing it each time.
func addDeflated(t *testing.T, w *zip.Writer, name string, content, compressed []byte, crc uint32) {
	t.Helper()
	f, err := w.CreateRaw(&zip.FileHeader{
		Name:               name,
		Method:             zip.Deflate,
		CRC32:              crc,
		CompressedSize64:   uint64(len(compressed)),
		UncompressedSize64: uint64(len(content)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(compressed); err != nil {
		t.Fatal(err)
	}
}

func deflate(t *testing.T, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func storeEntry(t *testing.T, w *zip.Writer, name string) {
	t.Helper()
	if _, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store}); err != nil {
		t.Fatal(err)
	}
}

var (
	manyEntriesOnce sync.Once
	manyEntriesZip  []byte
)

// tooManyEntries is a wheel with more entries than a package can have. It has
// over 65,535, so its end record is the zip64 form.
func tooManyEntries(t *testing.T) []byte {
	t.Helper()
	manyEntriesOnce.Do(func() {
		manyEntriesZip = buildZip(t, func(w *zip.Writer) {
			zipFile(t, w, "pkg/__init__.py", "x = 1\n")
			for i := range maxEntries {
				storeEntry(t, w, fmt.Sprintf("pkg/data/%d", i))
			}
		})
	})
	return manyEntriesZip
}

// Many top_level.txt files, each long: a wheel holds one, and every read cost its
// whole inflated length, 15 s for ten thousand of 300,000 lines.
func TestHostileTopLevelFlood(t *testing.T) {
	content := bytes.Repeat([]byte("x\n"), 300_000)
	compressed, crc := deflate(t, content), crc32.ChecksumIEEE(content)
	data := buildZip(t, func(w *zip.Writer) {
		zipFile(t, w, "pkg/__init__.py", "")
		for i := range 10_000 {
			addDeflated(t, w, fmt.Sprintf("p%d.dist-info/top_level.txt", i), content, compressed, crc)
		}
	})

	var contents *WheelContents
	var err error
	alloc, took := measure(func() { contents, err = extractBytes(data, "pkg") })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(contents.TopLevelPkgs, []string{"pkg"}) {
		t.Errorf("TopLevelPkgs = %v, want [pkg]", contents.TopLevelPkgs)
	}
	if took > 3*time.Second*racebuild.Slowdown || alloc > 64<<20 {
		t.Errorf("took %v and allocated %d MiB, want under %v and 64 MiB", took, alloc>>20, 3*time.Second*racebuild.Slowdown)
	}
}

// A top_level.txt of a hundred thousand names beside thirty thousand files was
// matched name by file: three billion prefix checks.
func TestHostileTopLevelNamesAgainstManyFiles(t *testing.T) {
	var list strings.Builder
	for i := range 100_000 {
		fmt.Fprintf(&list, "n%d\n", i)
	}
	data := buildZip(t, func(w *zip.Writer) {
		for i := range 30_000 {
			zipFile(t, w, fmt.Sprintf("d%d/__init__.py", i), "")
		}
		zipFile(t, w, "pkg-1.0.dist-info/top_level.txt", list.String())
	})

	var contents *WheelContents
	var err error
	_, took := measure(func() { contents, err = extractBytes(data, "pkg") })
	if err != nil {
		t.Fatal(err)
	}
	if len(contents.TopLevelPkgs) != 30_000 {
		t.Errorf("TopLevelPkgs has %d names, want the 30000 directories, as for a top_level.txt that names none", len(contents.TopLevelPkgs))
	}
	if took > 5*time.Second*racebuild.Slowdown {
		t.Errorf("took %v, want under %v", took, 5*time.Second*racebuild.Slowdown)
	}
}

func TestWheelWithTooManyEntriesIsRefusedBeforeItIsRead(t *testing.T) {
	data := tooManyEntries(t)
	var err error
	alloc, _ := measure(func() { _, err = extractBytes(data, "pkg") })
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	// archive/zip allocates every record it parses, about 40 MiB for these.
	if alloc > 8<<20 {
		t.Errorf("allocated %d MiB, want the end record read alone", alloc>>20)
	}
}

func TestWheelDirectoryPastTheByteCapIsRefusedBeforeItIsRead(t *testing.T) {
	name := strings.Repeat("a", 65_000)
	data := buildZip(t, func(w *zip.Writer) {
		for i := range 280 {
			storeEntry(t, w, fmt.Sprintf("%05d%s", i, name))
		}
	})
	var err error
	alloc, _ := measure(func() { _, err = extractBytes(data, "pkg") })
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if alloc > 8<<20 {
		t.Errorf("allocated %d MiB, want the end record read alone", alloc>>20)
	}
}

func TestWheelEntryNames(t *testing.T) {
	deep := func(n int) string { return strings.Repeat("a/", n-1) + "m.py" }
	for _, tc := range []struct {
		name  string
		entry string
		want  error
	}{
		{"1,024 bytes", strings.Repeat("a", maxEntryName-3) + ".py", nil},
		{"1,025 bytes", strings.Repeat("a", maxEntryName-2) + ".py", ErrNoArtifact},
		{"32 segments", deep(maxEntrySegments), nil},
		{"33 segments", deep(maxEntrySegments + 1), ErrNoArtifact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := extractBytes(buildZip(t, func(w *zip.Writer) { zipFile(t, w, tc.entry, "x = 1") }), "pkg")
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}

	t.Run("a data file may be long and deep", func(t *testing.T) {
		contents, err := extractBytes(buildZip(t, func(w *zip.Writer) {
			zipFile(t, w, "pkg/__init__.py", "x = 1")
			zipFile(t, w, strings.Repeat("node_modules/", 40)+"index.js", "")
			zipFile(t, w, "pkg/"+strings.Repeat("b", 5_000), "")
		}), "pkg")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := contents.Files["pkg/__init__.py"]; !ok || len(contents.Files) != 1 {
			t.Errorf("Files = %d entries, want pkg/__init__.py alone", len(contents.Files))
		}
	})
}

func TestWeighRefusesWheelWithTooManyEntries(t *testing.T) {
	data := tooManyEntries(t)
	src, _ := weighSource(t, data, true)

	got, err := src.Weigh(context.Background(), "bigpkg", "1.0")
	if err != nil || got != 0 {
		t.Errorf("Weigh = (%d, %v), want (0, nil), as Fetch refuses it before it reads", got, err)
	}
}

func TestSdistZipWithAnOversizedDirectoryIsRefused(t *testing.T) {
	name := strings.Repeat("a", 65_000)
	_, err := fetchZip(t, buildZip(t, func(w *zip.Writer) {
		zipFile(t, w, "p-1/pkg/__init__.py", "")
		for i := range 280 {
			storeEntry(t, w, fmt.Sprintf("p-1/%05d%s", i, name))
		}
	}))
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func TestSdistEntryNames(t *testing.T) {
	deep := strings.Repeat("a/", maxEntrySegments) + "m.py"
	long := "p-1/pkg/" + strings.Repeat("a", maxEntryName) + ".py"

	t.Run("a deep source path", func(t *testing.T) {
		_, err := fetchTarGz(t, reg("p-1/pkg/__init__.py", ""), reg("p-1/"+deep, ""))
		if !errors.Is(err, ErrNoArtifact) {
			t.Errorf("err = %v, want ErrNoArtifact", err)
		}
	})
	t.Run("a long path of any kind", func(t *testing.T) {
		_, err := fetchTarGz(t, reg("p-1/pkg/__init__.py", ""), reg(strings.TrimSuffix(long, ".py")+".txt", ""))
		if !errors.Is(err, ErrNoArtifact) {
			t.Errorf("err = %v, want ErrNoArtifact", err)
		}
	})
	t.Run("a deep data path is skipped", func(t *testing.T) {
		c := mustFetchTarGz(t, reg("p-1/pkg/__init__.py", ""), reg("p-1/"+strings.Repeat("node_modules/", 40)+"x.js", ""))
		wantContents(t, c, []string{"pkg/__init__.py"}, []string{"pkg"})
	})
	t.Run("zip", func(t *testing.T) {
		_, err := fetchZip(t, buildZip(t, func(w *zip.Writer) {
			zipFile(t, w, "p-1/pkg/__init__.py", "")
			zipFile(t, w, "p-1/"+deep, "")
		}))
		if !errors.Is(err, ErrNoArtifact) {
			t.Errorf("err = %v, want ErrNoArtifact", err)
		}
	})
}

func TestSdistTopLevelTxt(t *testing.T) {
	var big strings.Builder
	for i := range 20_000 {
		fmt.Fprintf(&big, "n%d\n", i)
	}
	if big.Len() <= maxTopLevelTxt {
		t.Fatalf("fixture is %d bytes, want over %d", big.Len(), maxTopLevelTxt)
	}
	// Past the cap the file is ignored, so the layout rules choose: both packages stay.
	c := mustFetchTarGz(t,
		reg("p-1/pkg/__init__.py", ""),
		reg("p-1/other/__init__.py", ""),
		reg("p-1/pkg.egg-info/top_level.txt", big.String()+"pkg\n"),
	)
	wantContents(t, c, []string{"other/__init__.py", "pkg/__init__.py"}, []string{"other", "pkg"})

	c = mustFetchTarGz(t,
		reg("p-1/pkg/__init__.py", ""),
		reg("p-1/other/__init__.py", ""),
		reg("p-1/pkg.egg-info/top_level.txt", "pkg\n"),
	)
	wantContents(t, c, []string{"other/__init__.py", "pkg/__init__.py"}, []string{"pkg"})
}

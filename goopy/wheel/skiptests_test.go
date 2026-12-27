package wheel

import (
	"bytes"
	"context"
	"maps"
	"math/rand"
	"slices"
	"sync/atomic"
	"testing"
)

// countingReaderAt counts the bytes read from an archive.
type countingReaderAt struct {
	r    *bytes.Reader
	read atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.read.Add(int64(n))
	return n, err
}

// randomText returns n bytes that deflate hardly at all, so an entry's compressed
// size is about its inflated size.
func randomText(seed int64, n int) string {
	b := make([]byte, n)
	_, _ = rand.New(rand.NewSource(seed)).Read(b)
	return string(b)
}

// TestExtractPyFiles_TestCodeIsNeverRead is the goopy-speed intent: a wheel's test
// suites are not inflated or held, so they cost no transfer and no memory.
func TestExtractPyFiles_TestCodeIsNeverRead(t *testing.T) {
	const testBytes = 300 * 1024
	data := buildTestWheel(map[string]string{
		"pkg/__init__.py":                 "def api(): pass\n",
		"pkg/core.py":                     "def core(): pass\n",
		"pkg/test.py":                     "def public_test_helper(): pass\n",
		"pkg/testing/util.py":             "def util(): pass\n",
		"pkg/tests/test_core.py":          randomText(1, testBytes),
		"pkg/tests/conftest.py":           randomText(2, testBytes),
		"pkg/sub/test_sub.py":             randomText(3, testBytes),
		"pkg/test_top.py":                 randomText(4, testBytes),
		"pkg/stubs-only/core_test.pyi":    randomText(5, testBytes),
		"pkg-1.0.dist-info/top_level.txt": "pkg\n",
	})
	ra := &countingReaderAt{r: bytes.NewReader(data)}

	contents, err := extractPyFiles(ra, int64(len(data)), "pkg")
	if err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(maps.Keys(contents.Files))
	want := []string{"pkg/__init__.py", "pkg/core.py", "pkg/test.py", "pkg/testing/util.py"}
	if !slices.Equal(got, want) {
		t.Errorf("Files = %v, want %v", got, want)
	}
	if read := ra.read.Load(); read > testBytes {
		t.Errorf("read %d bytes of a %d byte archive that holds %d bytes of test code; want less than one test file's worth", read, len(data), 5*testBytes)
	}
}

// A package the wheel declares keeps its name when every file of it is test code,
// as it did when test files were kept and dropped later. Otherwise the names
// would fall back to inference, and undeclared directories would become packages.
func TestExtractPyFiles_TestOnlyPackageStillCountsAsDeclared(t *testing.T) {
	data := buildTestWheel(map[string]string{
		"pkg/tests/test_a.py":             "def test_a(): pass\n",
		"other/x.py":                      "def x(): pass\n",
		"pkg-1.0.dist-info/top_level.txt": "pkg\n",
	})
	contents, err := extractBytes(data, "pkg")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"pkg"}; !slices.Equal(contents.TopLevelPkgs, want) {
		t.Errorf("TopLevelPkgs = %v, want %v", contents.TopLevelPkgs, want)
	}
	if _, ok := contents.Files["other/x.py"]; !ok {
		t.Error("other/x.py was dropped")
	}
}

// TestWeigh_LeavesOutTestCode checks that admission charges for what extraction
// holds: a wheel's test suites weigh only their directory records, which stay in
// memory whether or not the files are read.
func TestWeigh_LeavesOutTestCode(t *testing.T) {
	without := rangeTestFiles()
	with := maps.Clone(without)
	// Incompressible and longer than a gap a request spans, so a plan that read
	// them would show.
	with["bigpkg/tests/test_core.py"] = randomText(7, 200*1024)
	with["bigpkg/tests/conftest.py"] = randomText(8, 200*1024)

	weigh := func(files map[string]string) int64 {
		src, _ := weighSource(t, buildBigWheel(t, files, 9*1024*1024), true)
		got, err := src.Weigh(context.Background(), "bigpkg", "1.0")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	added := int64(len(with) - len(without))
	if got, want := weigh(with), weigh(without)+added*entryWeight; got != want {
		t.Errorf("Weigh with test code = %d, want %d, the weight without it plus %d directory records", got, want, added)
	}
}

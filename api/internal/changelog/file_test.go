package changelog_test

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/pypx/api/internal/changelog"
)

// A file of exactly MaxFileBytes is read whole; one byte more is refused
// rather than cut, because a cut file would end mid-entry.
func TestReadFile_Limit(t *testing.T) {
	atLimit := strings.Repeat("a", changelog.MaxFileBytes)
	got, err := changelog.ReadFile(strings.NewReader(atLimit))
	if err != nil {
		t.Fatalf("file of exactly MaxFileBytes: error %v", err)
	}
	if len(got) != changelog.MaxFileBytes {
		t.Errorf("read %d bytes, want %d", len(got), changelog.MaxFileBytes)
	}

	_, err = changelog.ReadFile(strings.NewReader(atLimit + "a"))
	if !errors.Is(err, changelog.ErrFileTooLarge) {
		t.Errorf("file one byte over the limit: err = %v, want ErrFileTooLarge", err)
	}
}

// countingReader serves n bytes of "a" and records how many were read.
type countingReader struct {
	left int
	read int
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), c.left)
	for i := range n {
		p[i] = 'a'
	}
	c.left -= n
	c.read += n
	return n, nil
}

// A 100 MB file must cost the reader no more than the limit, not the whole
// file: the limit exists to bound memory, not only to report overflow.
func TestReadFile_StopsReadingAtTheLimit(t *testing.T) {
	r := &countingReader{left: 100 << 20}
	_, err := changelog.ReadFile(r)
	if !errors.Is(err, changelog.ErrFileTooLarge) {
		t.Fatalf("err = %v, want ErrFileTooLarge", err)
	}
	if r.read > changelog.MaxFileBytes+1 {
		t.Errorf("read %d bytes of a 100 MB file, want at most %d", r.read, changelog.MaxFileBytes+1)
	}
}

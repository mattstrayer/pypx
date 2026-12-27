package changelog_test

import (
	"errors"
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

package wheel

import (
	"context"
	"errors"
	"testing"
)

// The caps on a wheel's directory are checked before the directory is read. The
// ranged reader opens its archive on its own, so this holds the same cap there as
// TestWheelWithTooManyEntriesIsRefusedBeforeItIsRead holds for a downloaded wheel.
func TestFetchRefusesRangedWheelWithTooManyEntries(t *testing.T) {
	data := tooManyEntries(t)
	if int64(len(data)) <= rangeThreshold {
		t.Fatalf("the wheel is %d bytes, so it would be downloaded whole, not read by range", len(data))
	}
	src, _ := weighSource(t, data, true)

	_, err := src.Fetch(context.Background(), "bigpkg", "1.0")
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

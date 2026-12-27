package wheel

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// unreadInflateRatio estimates inflated source per archive byte when the archive's
// directory cannot be read. Pure-Python wheels reach about 4.2 (sympy, transformers).
const unreadInflateRatio = 5

// Weigh estimates the bytes an extraction of this package holds in memory: the
// inflated sources, the compressed bytes they are read from and the archive's
// directory records. Test suites are left out of the sources, since extraction
// never reads them. It transfers the package metadata and the wheel's central
// directory, not the sources, and keeps both for the Fetch that follows when the
// source has a Handoff.
//
// Wheel size alone does not predict this. pyarrow's wheel is 27.6 MiB with
// 2.7 MiB of source, and sympy's is 6 MiB with 25 MiB of source.
//
// A release with no wheel is weighed from the size of its sdist, since only reading
// the whole sdist would show its sources.
//
// Weigh returns an error only if the metadata cannot be read. A file that Fetch
// would reject weighs nothing, because Fetch fails before it reads any data.
func (s *Source) Weigh(ctx context.Context, name, version string) (int64, error) {
	wheels, sdists, resolved, err := s.fetchRelease(ctx, name, version)
	if err != nil {
		return 0, fmt.Errorf("fetching file URLs: %w", err)
	}
	var seed *rangeSeed
	if s.Handoff != nil {
		// What was read here is for the Fetch that follows, which reads the same
		// release and the tail of the same wheel.
		defer func() {
			s.Handoff.put(handoffKey(s.BaseURL, name, version), release{wheels, sdists, resolved}, seed)
		}()
	}
	if len(wheels) == 0 {
		if len(sdists) == 0 {
			return 0, nil
		}
		return s.weighSdist(selectSdist(sdists)), nil
	}
	w := selectWheel(wheels)
	if w.Size <= rangeThreshold && w.Size > s.MaxSize {
		return 0, nil
	}
	limit := s.MaxRangeSize
	if limit <= 0 {
		limit = DefaultMaxRangeSize
	}
	if w.Size > limit {
		return 0, nil
	}

	unread := unreadInflateRatio*w.Size + w.Size
	ra, err := newHTTPReaderAt(ctx, s.HTTPClient, w.URL, w.Size)
	if err != nil {
		return unread, nil
	}
	r, err := openZip(ra, w.Size)
	if errors.Is(err, ErrTooLarge) {
		return 0, nil // Fetch refuses it before it reads anything.
	}
	if err != nil {
		return unread, nil
	}

	var source, compressed int64
	testDirs := TestDirs(sourceEntryNames(r.File))
	for _, f := range r.File {
		if isSourceEntry(f.Name) && !IsTestModule(SourcePath(f.Name), testDirs) {
			source += int64(f.UncompressedSize64)
			compressed += int64(f.CompressedSize64)
		}
	}
	// Every directory record stays in memory while the package is read, source or not.
	held := int64(len(r.File)) * entryWeight
	if w.Size <= rangeThreshold {
		// fetchWheel downloads a small wheel whole, so all of it is held.
		return source + w.Size + held, nil
	}
	// A ranged read holds the spans it plans, which cover the compressed sources and
	// the small gaps it joins them across, until the entries inside are read.
	plan, err := ra.plan(r)
	seed = ra.seed()
	switch {
	case errors.Is(err, ErrTooLarge):
		return 0, nil
	case err != nil:
		return source + compressed + held, nil
	}
	return source + plan.bytes + held, nil
}

// weighSdist estimates what fetchSdist holds in memory for f.
func (s *Source) weighSdist(f WheelFile) int64 {
	if f.Size > s.MaxSize || !isReadableSdist(f.Filename) {
		return 0
	}
	return unreadInflateRatio*f.Size + f.Size
}

// isSourceEntry reports whether a zip entry counts toward an extraction's weight.
// Stub files count, since a .pyi is parsed like a .py.
func isSourceEntry(name string) bool {
	return !strings.Contains(name, "__pycache__") &&
		(strings.HasSuffix(name, ".py") || strings.HasSuffix(name, ".pyi"))
}

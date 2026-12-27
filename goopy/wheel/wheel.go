package wheel

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	neturl "net/url"
	"slices"
	"strings"
	"time"
)

const (
	DefaultMaxSize = 50 * 1024 * 1024 // 50 MB compressed download cap

	// DefaultMaxRangeSize caps the size of wheels read with range requests.
	// Only the central directory and .py and .pyi entries are transferred.
	DefaultMaxRangeSize = 2 * 1024 * 1024 * 1024 // 2 GiB

	// rangeThreshold is the wheel size above which range requests replace a
	// whole download.
	rangeThreshold = 8 * 1024 * 1024 // 8 MiB

	pypiBaseURL = "https://pypi.org"

	// MaxDecompressedTotal caps the cumulative inflated size of all extracted
	// .py and .pyi sources, guarding against zip bombs. Test code is never inflated,
	// so it does not count. Generous vs. real packages. It does not protect a 512 MB
	// container: parsing a package near this cap holds far more than its source, so
	// the caller must limit extractions too.
	MaxDecompressedTotal = 200 * 1024 * 1024 // 200 MB

	// MaxDecompressedFile caps a single inflated .py or .pyi entry.
	MaxDecompressedFile = 32 * 1024 * 1024 // 32 MB

	// maxFileCount caps the number of extracted entries.
	maxFileCount = 50_000

	// stubDirSuffix marks a PEP 561 stub directory: "foo-stubs" describes "foo".
	stubDirSuffix = "-stubs"
)

// Sentinel errors. Callers use errors.Is to distinguish failure classes.
var (
	// ErrNotFound means PyPI has no such package/version (HTTP 404).
	ErrNotFound = errors.New("wheel: package version not found")
	// ErrNoArtifact means the release exists but has no extractable artifact: it
	// has no files, or an sdist with no Python sources, an unsupported format or
	// an unsafe path.
	ErrNoArtifact = errors.New("wheel: no extractable artifact")
	// ErrTooLarge means the selected artifact exceeds MaxSize (MaxRangeSize for ranged
	// reads) or a cap on its inflated contents.
	ErrTooLarge = errors.New("wheel: artifact exceeds size limit")
)

// WheelFile represents a distribution file from PyPI: a wheel or an sdist.
type WheelFile struct {
	Filename string
	URL      string
	Size     int64
}

// WheelContents holds the extracted .py and .pyi files from a wheel or sdist.
type WheelContents struct {
	Files map[string][]byte // relative path -> source bytes
	// TopLevelPkgs lists import names. A stub directory "foo-stubs" counts as "foo".
	TopLevelPkgs []string
	// Version is the release version PyPI reported. Fetch sets it, so a
	// request for the latest release (empty version) learns the version it got.
	Version string
}

// Fetcher downloads and extracts Python source and stub files from a package
// distribution.
type Fetcher interface {
	Fetch(ctx context.Context, name, version string) (*WheelContents, error)
}

// Source is the default Fetcher that downloads distributions from PyPI.
type Source struct {
	HTTPClient *http.Client
	MaxSize    int64
	// MaxRangeSize caps wheels read by range request; 0 means DefaultMaxRangeSize.
	MaxRangeSize int64
	BaseURL      string // PyPI base URL, defaults to https://pypi.org
	// Handoff, when set, lets a Fetch reuse what a Weigh of the same release read.
	Handoff *Handoff
}

// NewSource creates a new wheel Source with defaults.
func NewSource() *Source {
	return &Source{
		HTTPClient:   &http.Client{Timeout: 60 * time.Second, Transport: Transport()},
		MaxSize:      DefaultMaxSize,
		MaxRangeSize: DefaultMaxRangeSize,
		BaseURL:      pypiBaseURL,
		Handoff:      sharedHandoff,
	}
}

// Compile-time check that Source implements Fetcher.
var _ Fetcher = (*Source)(nil)

// Fetch returns the .py and .pyi file contents of the given package and version. It
// reads a wheel, or the sdist if the release has no wheel.
func (s *Source) Fetch(ctx context.Context, name, version string) (*WheelContents, error) {
	rel, seed, err := s.releaseForFetch(ctx, name, version)
	if err != nil {
		return nil, fmt.Errorf("fetching file URLs: %w", err)
	}
	var contents *WheelContents
	switch {
	case len(rel.wheels) > 0:
		contents, err = s.fetchWheel(ctx, selectWheel(rel.wheels), name, seed)
	case len(rel.sdists) > 0:
		contents, err = s.fetchSdist(ctx, selectSdist(rel.sdists), name)
	default:
		err = fmt.Errorf("%s==%s (no wheel or sdist): %w", name, rel.resolved, ErrNoArtifact)
	}
	if err != nil {
		return nil, err
	}
	contents.Version = rel.resolved
	return contents, nil
}

// releaseForFetch returns the release's listing, and the tail of its wheel if a
// Weigh of it already read that. A Weigh hands over what it read only to the one
// Fetch that follows it.
func (s *Source) releaseForFetch(ctx context.Context, name, version string) (release, *rangeSeed, error) {
	if s.Handoff != nil {
		if e, ok := s.Handoff.take(handoffKey(s.BaseURL, name, version)); ok {
			return e.release, e.seed, nil
		}
	}
	wheels, sdists, resolved, err := s.fetchRelease(ctx, name, version)
	return release{wheels, sdists, resolved}, nil, err
}

// fetchWheel reads one wheel. Wheels above rangeThreshold are read with HTTP
// range requests, so only the central directory and the .py and .pyi entries
// cross the network. If the server refuses ranges, it falls back to a whole download.
func (s *Source) fetchWheel(ctx context.Context, w WheelFile, name string, seed *rangeSeed) (*WheelContents, error) {
	if w.Size <= rangeThreshold {
		return s.fetchWhole(ctx, w, name)
	}
	limit := s.MaxRangeSize
	if limit <= 0 {
		limit = DefaultMaxRangeSize
	}
	if w.Size > limit {
		return nil, fmt.Errorf("%d bytes (max %d): %w", w.Size, limit, ErrTooLarge)
	}
	ra, err := openHTTPReaderAt(ctx, s.HTTPClient, w.URL, w.Size, seed)
	if err == nil {
		var contents *WheelContents
		contents, err = extractRanged(ra, w.Size, name)
		if err == nil {
			return contents, nil
		}
	}
	if errors.Is(err, errRangeUnsupported) {
		return s.fetchWhole(ctx, w, name)
	}
	return nil, fmt.Errorf("reading wheel by range: %w", err)
}

// fetchWhole downloads the whole wheel, which must fit within MaxSize.
func (s *Source) fetchWhole(ctx context.Context, w WheelFile, name string) (*WheelContents, error) {
	if w.Size > s.MaxSize {
		return nil, fmt.Errorf("%d bytes (max %d): %w", w.Size, s.MaxSize, ErrTooLarge)
	}
	data, err := s.download(ctx, w.URL)
	if err != nil {
		return nil, fmt.Errorf("downloading wheel: %w", err)
	}
	if int64(len(data)) > s.MaxSize {
		return nil, fmt.Errorf("download exceeds %d bytes: %w", s.MaxSize, ErrTooLarge)
	}
	return extractPyFiles(bytes.NewReader(data), int64(len(data)), name)
}

// fetchRelease lists the wheels and sdists of one release and returns the release
// version. An empty version selects the latest release.
func (s *Source) fetchRelease(ctx context.Context, name, version string) (wheels, sdists []WheelFile, resolved string, err error) {
	base := s.BaseURL
	if base == "" {
		base = pypiBaseURL
	}
	url := fmt.Sprintf("%s/pypi/%s/json", base, neturl.PathEscape(name))
	if version != "" {
		url = fmt.Sprintf("%s/pypi/%s/%s/json", base, neturl.PathEscape(name), neturl.PathEscape(version))
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, nil, "", err
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, "", fmt.Errorf("%s==%s: %w", name, version, ErrNotFound)
	}
	if resp.StatusCode != 200 {
		return nil, nil, "", fmt.Errorf("PyPI returned %d", resp.StatusCode)
	}

	var pypiResp struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
		URLs []struct {
			Filename    string `json:"filename"`
			URL         string `json:"url"`
			Size        int64  `json:"size"`
			PackageType string `json:"packagetype"`
		} `json:"urls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pypiResp); err != nil {
		return nil, nil, "", err
	}

	for _, u := range pypiResp.URLs {
		f := WheelFile{Filename: u.Filename, URL: u.URL, Size: u.Size}
		switch u.PackageType {
		case "bdist_wheel":
			wheels = append(wheels, f)
		case "sdist":
			sdists = append(sdists, f)
		}
	}
	resolved = pypiResp.Info.Version
	if resolved == "" {
		resolved = version
	}
	return wheels, sdists, resolved, nil
}

// selectWheel picks one wheel deterministically: pure (none-any) wheels first,
// then smallest size, then lexicographically smallest filename. The result is
// independent of the order PyPI returns files in.
func selectWheel(wheels []WheelFile) WheelFile {
	best := wheels[0]
	for _, w := range wheels[1:] {
		if wheelLess(w, best) {
			best = w
		}
	}
	return best
}

func wheelLess(a, b WheelFile) bool {
	ap, bp := strings.Contains(a.Filename, "none-any"), strings.Contains(b.Filename, "none-any")
	if ap != bp {
		return ap
	}
	if a.Size != b.Size {
		return a.Size < b.Size
	}
	return a.Filename < b.Filename
}

func (s *Source) download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	// The client returns at most ContentLength bytes of body, so it is a safe size
	// for the buffer, within the cap.
	return readSized(resp.Body, resp.ContentLength, s.MaxSize+1)
}

// readSized reads r to EOF, but at most limit bytes, into a buffer that holds size
// bytes and one more, so a read of exactly size bytes allocates once and needs no
// copy. io.ReadAll grows by doubling and copies into a right-sized slice at the end,
// which allocated about twice the data. A size that is wrong or below zero only
// costs the growth that ReadAll would have paid: size never exceeds limit.
func readSized(r io.Reader, size, limit int64) ([]byte, error) {
	buf := make([]byte, 0, max(min(size, limit-1), 0)+1)
	r = io.LimitReader(r, limit)
	for {
		if len(buf) == cap(buf) {
			buf = slices.Grow(buf, 512)
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return buf, err
		}
	}
}

// entryReadHint sizes the buffer for one zip entry from its header. The header is
// untrusted: an archive/zip reader fails an entry whose real size differs from it,
// but only after the read, so a lie must not cost more than a plausible entry. The
// hint stays within the caps that apply to the entry, and within entryMaxRatio times
// its compressed size. Source text deflates about 4 to 5 times (sympy and
// transformers); a stream above entryMaxRatio only pays for growing its buffer.
func entryReadHint(f *zip.File, totalSoFar int64) int64 {
	hint := min(int64(f.UncompressedSize64), MaxDecompressedFile, MaxDecompressedTotal-totalSoFar)
	return max(min(hint, int64(f.CompressedSize64)*entryMaxRatio+entryMinHint), 0)
}

const (
	// entryMaxRatio bounds the buffer an entry's header can ask for.
	entryMaxRatio = 32
	// entryMinHint lets a tiny entry, such as an empty __init__.py, size its buffer
	// from the header at any ratio.
	entryMinHint = 1024
)

// isEntryCorrupt reports whether err means one zip entry holds bad data. Such
// an entry is skipped. Any other error (network failure, timeout, a server
// that stops honouring ranges) must abort extraction, or the caller would
// cache a partial result.
func isEntryCorrupt(err error) bool {
	var flateErr flate.CorruptInputError
	return errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrAlgorithm) ||
		errors.Is(err, zip.ErrChecksum) || errors.As(err, &flateErr)
}

func extractPyFiles(ra io.ReaderAt, size int64, pkgName string) (*WheelContents, error) {
	r, err := openZip(ra, size)
	if err != nil {
		return nil, err
	}
	return extractEntries(r, pkgName, nil)
}

// extractRanged is extractPyFiles over a ranged read. It fetches the planned spans
// first, in parallel, and drops each as the entries inside it are read.
func extractRanged(ra *httpReaderAt, size int64, pkgName string) (*WheelContents, error) {
	r, err := openZip(ra, size)
	if err != nil {
		return nil, err
	}
	plan, err := ra.plan(r)
	if errors.Is(err, ErrTooLarge) {
		return nil, fmt.Errorf("wheel sources exceed the total decompression budget (%d bytes): %w", MaxDecompressedTotal, err)
	}
	var before func(i int)
	if err == nil {
		if err := ra.prefetch(plan.spans); err != nil {
			return nil, err
		}
		if plan.monotonic {
			before = func(i int) {
				if plan.starts[i] >= 0 {
					ra.releaseBefore(plan.starts[i])
				}
			}
		}
	}
	// Without a plan, entries read through the block cache as they always did.
	return extractEntries(r, pkgName, before)
}

// extractEntries reads the sources of an opened archive. before, if set, runs with
// the index of each entry about to be read.
func extractEntries(r *zip.Reader, pkgName string, before func(i int)) (*WheelContents, error) {
	contents := &WheelContents{
		Files: make(map[string][]byte),
	}

	// The central directory names every source file, so test code is known before
	// any entry is read. It is neither fetched, inflated, held nor counted against
	// the decompression budget.
	testDirs := TestDirs(sourceEntryNames(r.File))
	// skipped holds the test files left unread. The rules that pick a package's
	// top-level names still count them, as they did when the files were kept.
	var skipped []string

	// totalDecompressed counts the names of kept files with their bytes: a kept name
	// is held as a map key.
	var totalDecompressed int64
	var topLevel string
	haveTopLevel := false
	for i, f := range r.File {
		if strings.Contains(f.Name, "__pycache__") {
			continue
		}

		if len(contents.Files)+len(skipped) >= maxFileCount {
			return nil, fmt.Errorf("wheel has too many files (max %d): %w", maxFileCount, ErrTooLarge)
		}

		if strings.HasSuffix(f.Name, ".dist-info/top_level.txt") {
			// Only the wheel's own metadata counts: exactly {name}.dist-info/top_level.txt.
			// Vendored distributions (pkg/_vendor/x.dist-info/...) must not overwrite it.
			// A wheel has one, so the first that reads is the one used: reading each
			// would let a wheel with many of them cost a read apiece.
			if haveTopLevel || strings.Count(f.Name, "/") != 1 {
				continue
			}
			if before != nil {
				before(i)
			}
			rc, err := f.Open()
			if err != nil {
				if isEntryCorrupt(err) {
					continue
				}
				return nil, fmt.Errorf("opening %q: %w", f.Name, err)
			}
			data, err := io.ReadAll(io.LimitReader(rc, maxTopLevelTxt+1))
			_ = rc.Close()
			if err != nil {
				if isEntryCorrupt(err) {
					continue
				}
				return nil, fmt.Errorf("reading %q: %w", f.Name, err)
			}
			totalDecompressed += int64(len(data))
			haveTopLevel = true
			if len(data) <= maxTopLevelTxt {
				topLevel = string(data)
			}
			continue
		}

		if strings.HasSuffix(f.Name, ".py") || strings.HasSuffix(f.Name, ".pyi") {
			if !entryNameOK(f.Name) {
				return nil, fmt.Errorf("wheel entry name is too long or too deep (%d bytes): %w", len(f.Name), ErrNoArtifact)
			}
			if IsTestModule(SourcePath(f.Name), testDirs) {
				skipped = append(skipped, f.Name)
				continue
			}
			if before != nil {
				before(i)
			}
			rc, err := f.Open()
			if err != nil {
				if isEntryCorrupt(err) {
					continue
				}
				return nil, fmt.Errorf("opening %q: %w", f.Name, err)
			}
			// Read one byte past the per-file cap to detect an over-limit entry.
			src, err := readSized(rc, entryReadHint(f, totalDecompressed), MaxDecompressedFile+1)
			_ = rc.Close()
			if err != nil {
				if isEntryCorrupt(err) {
					continue
				}
				return nil, fmt.Errorf("reading %q: %w", f.Name, err)
			}
			if int64(len(src)) > MaxDecompressedFile {
				return nil, fmt.Errorf("wheel file %q exceeds per-file decompression cap (%d bytes): %w", f.Name, MaxDecompressedFile, ErrTooLarge)
			}
			totalDecompressed += int64(len(src)) + int64(len(f.Name))
			if totalDecompressed > MaxDecompressedTotal {
				return nil, fmt.Errorf("wheel exceeds total decompression budget (%d bytes): %w", MaxDecompressedTotal, ErrTooLarge)
			}
			contents.Files[f.Name] = src
		}
	}

	present := contents.Files
	if len(skipped) > 0 {
		present = maps.Clone(contents.Files)
		for _, name := range skipped {
			present[name] = nil
		}
	}
	if topLevel != "" {
		listed := map[string]struct{}{}
		listedNames(topLevel, providedNames(present), listed)
		contents.TopLevelPkgs = slices.Sorted(maps.Keys(listed))
	}
	if len(contents.TopLevelPkgs) == 0 {
		contents.TopLevelPkgs = inferTopLevel(present, pkgName)
	}

	return contents, nil
}

// sourceEntryNames lists the names of the archive entries that Weigh and extractPyFiles
// treat as sources.
func sourceEntryNames(files []*zip.File) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, f := range files {
			if isSourceEntry(f.Name) && !yield(f.Name) {
				return
			}
		}
	}
}

// listedNames adds to into the lines of a top_level.txt that name one of provided,
// without a "-stubs" suffix. A file can list any number of lines, so each is matched
// against the names the files provide, which a set answers at once.
func listedNames(content string, provided, into map[string]struct{}) {
	for line := range strings.SplitSeq(content, "\n") {
		name := strings.TrimSuffix(strings.TrimSpace(line), stubDirSuffix)
		if _, ok := provided[name]; ok && name != "" {
			into[name] = struct{}{}
		}
	}
}

// providedNames returns the import names the files provide: the first directory of
// a file below one, with a "-stubs" suffix removed, and the stem of a module at the
// root. The metadata directories .dist-info and .data provide none.
func providedNames(files map[string][]byte) map[string]struct{} {
	seen := map[string]struct{}{}
	for path := range files {
		dir, _, nested := strings.Cut(path, "/")
		if !nested {
			// Bare top-level file like "six.py" — the module name is the stem.
			dir = strings.TrimSuffix(strings.TrimSuffix(dir, ".pyi"), ".py")
		}
		if strings.HasSuffix(dir, ".dist-info") || strings.HasSuffix(dir, ".data") {
			continue
		}
		seen[strings.TrimSuffix(dir, stubDirSuffix)] = struct{}{}
	}
	return seen
}

func inferTopLevel(files map[string][]byte, pkgName string) []string {
	if seen := providedNames(files); len(seen) > 0 {
		return slices.Sorted(maps.Keys(seen))
	}
	return []string{NormalizeName(pkgName)}
}

// NormalizeName converts a PyPI package name to a Python import name.
func NormalizeName(name string) string {
	result := strings.ToLower(name)
	result = strings.ReplaceAll(result, "-", "_")
	result = strings.ReplaceAll(result, ".", "_")
	return result
}

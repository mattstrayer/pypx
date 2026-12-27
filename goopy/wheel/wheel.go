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
	// .py and .pyi sources, guarding against zip bombs. Generous vs. real
	// packages. It does not protect a 512 MB container: parsing a package near this
	// cap holds far more than its source, so the caller must limit extractions too.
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
}

// NewSource creates a new wheel Source with defaults.
func NewSource() *Source {
	return &Source{
		HTTPClient:   &http.Client{Timeout: 60 * time.Second, Transport: Transport()},
		MaxSize:      DefaultMaxSize,
		MaxRangeSize: DefaultMaxRangeSize,
		BaseURL:      pypiBaseURL,
	}
}

// Compile-time check that Source implements Fetcher.
var _ Fetcher = (*Source)(nil)

// Fetch returns the .py and .pyi file contents of the given package and version. It
// reads a wheel, or the sdist if the release has no wheel.
func (s *Source) Fetch(ctx context.Context, name, version string) (*WheelContents, error) {
	wheels, sdists, resolved, err := s.fetchRelease(ctx, name, version)
	if err != nil {
		return nil, fmt.Errorf("fetching file URLs: %w", err)
	}
	var contents *WheelContents
	switch {
	case len(wheels) > 0:
		contents, err = s.fetchWheel(ctx, selectWheel(wheels), name)
	case len(sdists) > 0:
		contents, err = s.fetchSdist(ctx, selectSdist(sdists), name)
	default:
		err = fmt.Errorf("%s==%s (no wheel or sdist): %w", name, resolved, ErrNoArtifact)
	}
	if err != nil {
		return nil, err
	}
	contents.Version = resolved
	return contents, nil
}

// fetchWheel reads one wheel. Wheels above rangeThreshold are read with HTTP
// range requests, so only the central directory and the .py and .pyi entries
// cross the network. If the server refuses ranges, it falls back to a whole download.
func (s *Source) fetchWheel(ctx context.Context, w WheelFile, name string) (*WheelContents, error) {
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
	ra, err := newHTTPReaderAt(ctx, s.HTTPClient, w.URL, w.Size)
	if err == nil {
		var contents *WheelContents
		contents, err = extractPyFiles(ra, w.Size, name)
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
	return io.ReadAll(io.LimitReader(resp.Body, s.MaxSize+1))
}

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

	contents := &WheelContents{
		Files: make(map[string][]byte),
	}

	// totalDecompressed counts the names of kept files with their bytes: a kept name
	// is held as a map key.
	var totalDecompressed int64
	var topLevel string
	haveTopLevel := false
	for _, f := range r.File {
		if strings.Contains(f.Name, "__pycache__") {
			continue
		}

		if len(contents.Files) >= maxFileCount {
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
			rc, err := f.Open()
			if err != nil {
				if isEntryCorrupt(err) {
					continue
				}
				return nil, fmt.Errorf("opening %q: %w", f.Name, err)
			}
			// Read one byte past the per-file cap to detect an over-limit entry.
			src, err := io.ReadAll(io.LimitReader(rc, MaxDecompressedFile+1))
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

	if topLevel != "" {
		listed := map[string]struct{}{}
		listedNames(topLevel, providedNames(contents.Files), listed)
		contents.TopLevelPkgs = slices.Sorted(maps.Keys(listed))
	}
	if len(contents.TopLevelPkgs) == 0 {
		contents.TopLevelPkgs = inferTopLevel(contents.Files, pkgName)
	}

	return contents, nil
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

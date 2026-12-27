package handler

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/textfmt"
	"github.com/pypx/goopy"
	"github.com/pypx/goopy/extractor"
	"github.com/pypx/goopy/model"
	"github.com/pypx/goopy/wheel"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

// DocsResponse is the response for GET /api/packages/{name}/docs.
type DocsResponse struct {
	Package   string `json:"package"`
	Version   string `json:"version"`
	Available bool   `json:"available"`
	// Reason says why Available is false when the cause is known: see the
	// docsReason constants. Empty for a package that parsed but has no public API.
	Reason      string      `json:"reason,omitempty"`
	StubPackage string      `json:"stub_package,omitempty"`
	Modules     []DocModule `json:"modules"`
}

// Values of DocsResponse.Reason.
const (
	docsReasonNoArtifact = "no_artifact"
	docsReasonTooLarge   = "too_large"
)

// DocModule is a Python module in the documentation.
type DocModule struct {
	Name string `json:"name"`
	// Docstring is the first paragraph of the module docstring.
	Docstring  string      `json:"docstring,omitempty"`
	Functions  []DocSymbol `json:"functions"`
	Classes    []DocSymbol `json:"classes"`
	Exceptions []DocSymbol `json:"exceptions"`
	// Constants lists the module attributes that isConstant accepts and the
	// module's "type X = ..." aliases.
	Constants []DocConstant `json:"constants,omitempty"`
	// Aliases lists names this module re-exports whose definition is published
	// under another module.
	Aliases []DocAlias `json:"aliases,omitempty"`
}

// DocConstant is a module constant or type alias. It is never a property, so it
// has only these fields of DocAttribute. Only a constant has a description, from
// the string after its assignment.
type DocConstant struct {
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	Description string `json:"description,omitempty"`
	Default     string `json:"default,omitempty"`
	// DefaultDigest identifies the full value when Default is truncated, so a diff
	// sees a change past the cut.
	DefaultDigest string `json:"default_digest,omitempty"`
}

// DocAlias is a public name that points at a definition published elsewhere.
type DocAlias struct {
	Name string `json:"name"`
	// Target is the dotted module and name of the definition. It can be a module
	// attribute, which has no symbol in this response.
	Target string `json:"target"`
}

// DocSymbol is a single documented symbol (function, class, or exception).
type DocSymbol struct {
	Name       string      `json:"name"`
	Kind       string      `json:"kind"`
	Signature  string      `json:"signature"`
	Docstring  string      `json:"docstring"`
	Parameters []DocParam  `json:"parameters"`
	Returns    *DocReturn  `json:"returns,omitempty"`
	Raises     []DocRaise  `json:"raises,omitempty"`
	Methods    []DocSymbol `json:"methods,omitempty"`
	// Classes lists the public classes nested in a class, in the same shape.
	Classes []DocSymbol `json:"classes,omitempty"`
	// Attributes is set on classes and exceptions, as an empty list if they have
	// none. omitzero keeps an empty list and drops the nil list of other kinds.
	Attributes []DocAttribute `json:"attributes,omitzero"`
	// Origin is the dotted module that defines a re-exported symbol.
	Origin string `json:"origin,omitempty"`
	// MethodKind is "classmethod" or "staticmethod" on a method bound that way, and
	// empty on any other symbol. The parameter list leaves out cls, so it cannot
	// show this.
	MethodKind string `json:"method_kind,omitempty"`
	// Decorators lists the decorators that mean something to a caller, as bare names
	// with no arguments: see servedDecorators. MethodKind alone carries classmethod
	// and staticmethod, so neither appears here.
	Decorators []string `json:"decorators,omitempty"`
	// Overloads holds the signature of each @overload. Signature stays the
	// implementation. On a class they are the overloads of its constructor.
	Overloads []string `json:"overloads,omitempty"`
}

// DocAttribute is a class attribute or property.
type DocAttribute struct {
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	Default     string `json:"default,omitempty"`
	// DefaultDigest identifies the full value when Default is truncated, so a diff
	// sees a change past the cut.
	DefaultDigest string `json:"default_digest,omitempty"`
	Description   string `json:"description"`
	IsProperty    bool   `json:"is_property"`
	Writable      bool   `json:"writable"`
}

// DocParam is a function parameter.
type DocParam struct {
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	Description string `json:"description"`
	Kind        string `json:"kind,omitempty"`
	Default     string `json:"default,omitempty"`
}

// DocReturn is the return type annotation and description.
type DocReturn struct {
	Type        string `json:"type,omitempty"`
	Description string `json:"description"`
}

// DocRaise is an exception documented in a docstring.
type DocRaise struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

const (
	// extractionBudget caps the weight of the extractions running at once. The
	// weight is goopy.WeighFromPyPI: source bytes plus the wheel bytes held to
	// read them and the archive's directory records. Test code adds only its
	// records, since extraction never reads it. Live memory
	// reaches several times that once the source is parsed. Two large packages
	// such as transformers and torch never fit together, and small ones still do.
	extractionBudget = 64 << 20
	// minExtractionCost is the least an extraction is charged. It bounds how many
	// run at once when all are small, and it pays for weighing one. A worker process
	// for a small package peaks at about 16 MiB: the Go runtime, its connections and
	// the wheel it reads.
	minExtractionCost = 16 << 20
	// unweighedExtractionCost is charged when the weight is unknown.
	unweighedExtractionCost = extractionBudget / 2
	// maxExtractionWeight is the weight past which a release is refused as too
	// large. A package of that weight does not fit in the container once parsed, and
	// charging it the whole budget lets it run but does not make it fit. The line sits
	// above pulumi-aws (131 MiB, which extracts inside the container with about
	// 120 MiB to spare) and below pulumi-gcp (150 MiB) and a hostile 12 MiB wheel with
	// 150 MiB of source.
	maxExtractionWeight = 144 << 20
)

const (
	// docsExtractTimeout bounds one shared extraction, including the wait for a
	// free extraction slot.
	docsExtractTimeout = 60 * time.Second
	// docsLatestTTL is how long a name-to-latest-version answer is reused.
	docsLatestTTL = 5 * time.Minute
	// docsCacheControl is sent on every docs route. None of them names a
	// version: each resolves the latest release, which changes at the next
	// release, so a year-long or immutable header would keep one release's docs
	// in browsers and at the Cloudflare edge long after it.
	docsCacheControl = "public, max-age=3600"
)

// DocsHandler serves rendered API documentation for a package.
type DocsHandler struct {
	pypi  *pypi.Client
	cache cache.Cacher
	// extract downloads and parses a distribution. Tests replace it.
	extract func(ctx context.Context, name, version string) (*model.Package, error)
	// weigh estimates the memory one extraction holds. Nil means unknown.
	weigh func(ctx context.Context, name, version string) (int64, error)
	// sf collapses concurrent extractions of one (name, version) into one.
	sf singleflight.Group
	// budget limits the weight of concurrent extractions to extractionBudget.
	budget *semaphore.Weighted
	// workTimeout bounds one shared extraction. Tests shorten it.
	workTimeout time.Duration
	// maxEncoded replaces maxEncodedDocs when set. Tests lower it.
	maxEncoded int
	// stubs replaces resolveStubs in tests.
	stubs func(ctx context.Context, name, version string) (stubIndex, string)
	// worker runs each extraction in a child process. Nil extracts in this process,
	// which only tests and the worker itself do.
	worker *extractionWorker
}

// DocsOption changes how NewDocsHandler builds a DocsHandler.
type DocsOption func(*DocsHandler)

// NewDocsHandler creates a new DocsHandler.
func NewDocsHandler(pypiClient *pypi.Client, c cache.Cacher, opts ...DocsOption) *DocsHandler {
	h := &DocsHandler{
		pypi:        pypiClient,
		cache:       c,
		extract:     goopy.ExtractDocsFromPyPI,
		weigh:       goopy.WeighFromPyPI,
		budget:      semaphore.NewWeighted(extractionBudget),
		workTimeout: docsExtractTimeout,
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// Get handles GET /api/packages/{name}/docs.
func (h *DocsHandler) Get(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}

	encoded, err := h.fetchDocsBytes(r.Context(), name)
	if err != nil {
		switch {
		case errors.Is(err, ErrDocsPackageNotFound):
			http.Error(w, "package not found", http.StatusNotFound)
		default:
			http.Error(w, "documentation extraction failed", http.StatusBadGateway)
		}
		return
	}

	w.Header().Set("Cache-Control", docsCacheControl)
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

// DocsStatusResponse is the response for GET /api/packages/{name}/docs/status.
type DocsStatusResponse struct {
	Available bool `json:"available"`
}

// GetStatus handles GET /api/packages/{name}/docs/status. It reports whether
// docs exist without sending the full docs payload.
func (h *DocsHandler) GetStatus(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}

	encoded, err := h.fetchDocsBytes(r.Context(), name)
	if err != nil {
		switch {
		case errors.Is(err, ErrDocsPackageNotFound):
			http.Error(w, "package not found", http.StatusNotFound)
		default:
			http.Error(w, "documentation extraction failed", http.StatusBadGateway)
		}
		return
	}

	available, _ := docsAvailable(encoded)
	w.Header().Set("Cache-Control", docsCacheControl)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(DocsStatusResponse{Available: available}) //nolint:errcheck
}

// Sentinel errors for the docs path. Callers map these to HTTP statuses.
var (
	ErrDocsPackageNotFound  = errors.New("docs: package not found")
	ErrDocsExtractionFailed = errors.New("docs: extraction failed")
	ErrDocsUpstreamFailed   = errors.New("docs: upstream metadata fetch failed")
)

// fetchDocs returns the cached or freshly-extracted DocsResponse for a package's
// LATEST version, after resolving it via PyPI.
func (h *DocsHandler) fetchDocs(ctx context.Context, name string) (DocsResponse, []byte, error) {
	version, err := h.latestVersion(ctx, name)
	if err != nil {
		return DocsResponse{}, nil, err
	}
	return h.docsAtVersion(ctx, name, version, true)
}

// fetchDocsBytes returns the encoded docs JSON for a package's latest version.
// A cache hit returns the stored bytes without decoding them.
func (h *DocsHandler) fetchDocsBytes(ctx context.Context, name string) ([]byte, error) {
	version, err := h.latestVersion(ctx, name)
	if err != nil {
		return nil, err
	}
	_, data, err := h.docsAtVersion(ctx, name, version, false)
	return data, err
}

// latestVersion resolves the latest version of a package. The answer is reused
// for docsLatestTTL. If PyPI fails, a stale answer is served.
func (h *DocsHandler) latestVersion(ctx context.Context, name string) (string, error) {
	key := "docs-latest:" + pypi.NormalizeName(name)
	data, fresh, cerr := h.cache.Get(key, docsLatestTTL)
	if cerr == nil && data != nil && fresh {
		return string(data), nil
	}

	pkg, err := h.pypi.FetchPackage(ctx, name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			return "", ErrDocsPackageNotFound
		}
		if cerr == nil && data != nil {
			return string(data), nil
		}
		return "", fmt.Errorf("%w: %v", ErrDocsUpstreamFailed, err)
	}
	h.cache.Set(key, []byte(pkg.Info.Version), docsLatestTTL) //nolint:errcheck
	return pkg.Info.Version, nil
}

// docsAvailable reads the "available" field of encoded docs JSON. It stops at
// that field, so it does not decode the modules. ok is false if the JSON is
// malformed or has no such field.
func docsAvailable(data []byte) (available, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false, false
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return false, false
		}
		key, _ := keyTok.(string)
		if key == "available" {
			var v bool
			if err := dec.Decode(&v); err != nil {
				return false, false
			}
			return v, true
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false, false
		}
	}
	return false, false
}

// DocsCacheKey returns the cache key for extracted docs. The key embeds
// goopy.ExtractorVersion so an extractor change makes old entries unreachable.
func DocsCacheKey(name, version string) string {
	return fmt.Sprintf("docs:v%d:%s:%s", goopy.ExtractorVersion, pypi.NormalizeName(name), version)
}

// DocsErrKey returns the cache key for a cached docs extraction error.
func DocsErrKey(name, version string) string {
	return fmt.Sprintf("docs-err:v%d:%s:%s", goopy.ExtractorVersion, pypi.NormalizeName(name), version)
}

// DiffFormatVersion is bumped when the way a diff section is computed changes,
// because diffs are cached forever and would otherwise keep the old answer.
// Version 2: dependency changes ignore extras and keep environment markers.
// Version 3: the JSON diff uses snake_case keys, so PascalCase rows are never served.
const DiffFormatVersion = 3

// DiffTextKey and DiffJSONKey return cache keys for rendered diffs. Diffs derive
// from docs, so they carry the same extractor version, and DiffFormatVersion.
func DiffTextKey(name, from, to string) string {
	return fmt.Sprintf("diff:v%d:f%d:%s:%s:%s", goopy.ExtractorVersion, DiffFormatVersion, pypi.NormalizeName(name), from, to)
}

// DiffJSONKey versions the body shape as well as the extractor: "v2" marks the
// snake_case diff JSON, so rows cached with PascalCase keys are never served.
func DiffJSONKey(name, from, to string) string {
	return fmt.Sprintf("diffjson:v%d:f%d:%s:%s:%s", goopy.ExtractorVersion, DiffFormatVersion, pypi.NormalizeName(name), from, to)
}

const (
	// docsErrTTL is how long a docs extraction failure suppresses retries.
	docsErrTTL = 5 * time.Minute
	// docsEmptyTTL is how long an Available:false result is served before
	// extraction runs again. Available:true results never expire.
	docsEmptyTTL = 24 * time.Hour
)

// isClientCancel reports whether a failure came from the caller cancelling the
// request (for example a closed browser tab). That says nothing about the
// package, so it must not write the shared error key. Deadline expiry does not
// count: a package that always times out should stay cached as failed.
func isClientCancel(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled)
}

// fetchDocsAtVersion returns the cached or freshly-extracted DocsResponse for
// a specific (name, version) pair. Cache key is "docs:v{ExtractorVersion}:{name}:{version}",
// indefinite TTL. The diff handler uses it for arbitrary historical versions. On
// cache hit returns the original cached bytes (no re-marshal).
//
// A version with a Reason returns ErrDocsExtractionFailed: its empty module list
// says nothing about its API, so a diff must not read it as "everything removed".
func (h *DocsHandler) fetchDocsAtVersion(ctx context.Context, name, version string) (DocsResponse, []byte, error) {
	resp, data, err := h.docsAtVersion(ctx, name, version, true)
	if err == nil && resp.Reason != "" {
		return DocsResponse{}, nil, ErrDocsExtractionFailed
	}
	return resp, data, err
}

// docsAtVersion is fetchDocsAtVersion with a choice about decoding. With
// decode false, it returns only the bytes and the DocsResponse is zero.
func (h *DocsHandler) docsAtVersion(ctx context.Context, name, version string, decode bool) (DocsResponse, []byte, error) {
	if resp, data, ok := h.cachedDocs(name, version, decode); ok {
		return resp, data, nil
	}

	errKey := DocsErrKey(name, version)
	if data, fresh, cerr := h.cache.Get(errKey, docsErrTTL); cerr == nil && data != nil && fresh {
		return DocsResponse{}, nil, ErrDocsExtractionFailed
	}

	if ctx.Err() != nil {
		return DocsResponse{}, nil, ErrDocsExtractionFailed
	}

	// Concurrent misses for one (name, version) share one extraction. The shared
	// work runs on its own context, so one caller leaving does not fail the
	// others. A caller whose own context ends returns without writing anything.
	ch := h.sf.DoChan(pypi.NormalizeName(name)+":"+version, func() (any, error) {
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.workTimeout)
		defer cancel()
		return h.extractAndCache(workCtx, name, version)
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return DocsResponse{}, nil, res.Err
		}
		encoded := res.Val.([]byte)
		if !decode {
			return DocsResponse{}, encoded, nil
		}
		var resp DocsResponse
		if err := json.Unmarshal(encoded, &resp); err != nil {
			return DocsResponse{}, nil, ErrDocsExtractionFailed
		}
		return resp, encoded, nil
	case <-ctx.Done():
		return DocsResponse{}, nil, ErrDocsExtractionFailed
	}
}

// cachedDocs returns a usable cached docs entry. A corrupt entry, or an
// Available:false entry past docsEmptyTTL, counts as a miss.
func (h *DocsHandler) cachedDocs(name, version string, decode bool) (DocsResponse, []byte, bool) {
	data, fresh, err := h.cache.Get(DocsCacheKey(name, version), docsEmptyTTL)
	if err != nil || data == nil {
		return DocsResponse{}, nil, false
	}
	if decode {
		var resp DocsResponse
		if json.Unmarshal(data, &resp) == nil && (resp.Available || fresh) {
			return resp, data, true
		}
		return DocsResponse{}, nil, false
	}
	if available, ok := docsAvailable(data); ok && (available || fresh) {
		return DocsResponse{}, data, true
	}
	return DocsResponse{}, nil, false
}

// admit waits until the extraction's weight fits in the budget, and returns the
// amount to release. A weight above the budget is charged as the whole budget, so
// that extraction runs alone, and one above maxExtractionWeight is refused with
// wheel.ErrTooLarge. The wait ends when ctx ends.
func (h *DocsHandler) admit(ctx context.Context, name, version string) (int64, error) {
	cost, err := h.extractionCost(ctx, name, version)
	if err != nil {
		return 0, err
	}
	if err := h.budget.Acquire(ctx, cost); err != nil {
		return 0, err
	}
	return cost, nil
}

// extractionCost weighs an extraction while holding minExtractionCost, so a burst
// of cold packages cannot read many central directories at once. A failure to
// weigh is not an error here: the extraction itself reports the real failure.
func (h *DocsHandler) extractionCost(ctx context.Context, name, version string) (int64, error) {
	if h.weigh == nil {
		return unweighedExtractionCost, nil
	}
	if err := h.budget.Acquire(ctx, minExtractionCost); err != nil {
		return 0, err
	}
	defer h.budget.Release(minExtractionCost)

	weight, err := h.weigh(ctx, name, version)
	if err != nil {
		return unweighedExtractionCost, nil
	}
	if weight > maxExtractionWeight {
		return 0, fmt.Errorf("%w: %d MiB of source and archive, at most %d MiB are read", wheel.ErrTooLarge, weight>>20, maxExtractionWeight>>20)
	}
	return min(max(weight, minExtractionCost), extractionBudget), nil
}

// extractAndCache runs one extraction within the memory budget and stores the
// result. ctx is detached from any request, so only a real failure or the work
// timeout writes the error key.
func (h *DocsHandler) extractAndCache(ctx context.Context, name, version string) (encoded []byte, err error) {
	errKey := DocsErrKey(name, version)

	// singleflight re-panics in a new goroutine that nothing can recover, so a
	// panic here would end the process. Contain it and cache it as a failure.
	defer func() {
		if p := recover(); p != nil {
			log.Printf("docs: panic extracting %s==%s: %v\n%s", name, version, p, debug.Stack())
			h.cache.Set(errKey, []byte(fmt.Sprintf("panic: %v", p)), docsErrTTL) //nolint:errcheck
			encoded, err = nil, ErrDocsExtractionFailed
		}
	}()

	// Stubs come first, outside the budget. A slow stub download then delays only
	// this package, and other extractions can run while it waits. A worker resolves
	// its own stubs: they are parsed from files that a stub package's maintainer
	// controls, so they belong in the child like everything else.
	var stubs stubIndex
	var stubPkgName string
	if h.worker == nil {
		stubs, stubPkgName = h.findStubs(ctx, name, version)
	}

	cost, aerr := h.admit(ctx, name, version)
	if aerr != nil {
		if reason := docsFailureReason(aerr); reason != "" {
			return h.storeDocs(name, version, DocsResponse{
				Package: name, Version: version, Reason: reason, Modules: []DocModule{},
			})
		}
		return nil, ErrDocsExtractionFailed
	}
	defer h.budget.Release(cost)

	if h.worker != nil {
		encoded, err = h.worker.run(ctx, name, version)
	} else {
		encoded, err = h.buildDocs(ctx, name, version, stubs, stubPkgName)
	}
	if err != nil {
		return h.failExtraction(ctx, name, version, err)
	}
	h.cache.Set(DocsCacheKey(name, version), encoded, 0) //nolint:errcheck
	return encoded, nil
}

// buildDocs extracts one release in this process and returns its encoded docs.
// It stores nothing: the caller decides what a result or a failure is worth.
func (h *DocsHandler) buildDocs(ctx context.Context, name, version string, stubs stubIndex, stubPkgName string) ([]byte, error) {
	resp, err := h.buildResponse(ctx, name, version, stubs, stubPkgName)
	if err != nil {
		return nil, err
	}
	return h.encodeOrTooLarge(name, version, resp)
}

// buildResponse extracts one release in this process and converts it to the
// response, which is not yet encoded.
func (h *DocsHandler) buildResponse(ctx context.Context, name, version string, stubs stubIndex, stubPkgName string) (DocsResponse, error) {
	result, err := h.extract(ctx, name, version)
	if err != nil {
		return DocsResponse{}, err
	}
	log.Print(extractionLogLine(name, version, result))
	if err := ctx.Err(); err != nil {
		return DocsResponse{}, fmt.Errorf("extraction interrupted by timeout: %w", err)
	}

	docsResp := convertToDocsResponse(name, version, result, stubs)
	docsResp.StubPackage = stubPkgName

	// resolveStubs swallows its errors, so a timeout during stub resolution
	// would otherwise cache an incomplete result.
	if ctx.Err() != nil {
		return DocsResponse{}, errDocsInterrupted
	}
	return docsResp, nil
}

// errDocsInterrupted means the work context ended after extraction succeeded.
// Nothing about the release is known from it, so it caches no failure.
var errDocsInterrupted = errors.New("docs: extraction interrupted")

// failExtraction decides what a failed extraction leaves behind, and returns the
// answer for the callers waiting on it.
func (h *DocsHandler) failExtraction(ctx context.Context, name, version string, err error) ([]byte, error) {
	if errors.Is(err, errDocsInterrupted) || isClientCancel(ctx, err) {
		return nil, ErrDocsExtractionFailed
	}
	// PyPI answered 404 for this version. No key is written, so the next request
	// asks PyPI again and also gets a 404.
	if errors.Is(err, wheel.ErrNotFound) {
		return nil, ErrDocsPackageNotFound
	}
	if reason := docsFailureReason(err); reason != "" {
		return h.storeDocs(name, version, DocsResponse{
			Package: name, Version: version, Reason: reason, Modules: []DocModule{},
		})
	}
	log.Printf("docs: extraction failed for %s==%s: %v", name, version, err)
	h.cache.Set(DocsErrKey(name, version), []byte(err.Error()), docsErrTTL) //nolint:errcheck
	return nil, ErrDocsExtractionFailed
}

// storeDocs encodes and caches one result. An Available:false row is extracted
// again after docsEmptyTTL. The caller gets the bytes only, so the decoded form is
// not held next to them.
func (h *DocsHandler) storeDocs(name, version string, resp DocsResponse) ([]byte, error) {
	encoded, err := h.encodeOrTooLarge(name, version, resp)
	if err != nil {
		return nil, err
	}
	h.cache.Set(DocsCacheKey(name, version), encoded, 0) //nolint:errcheck
	return encoded, nil
}

// encodeOrTooLarge encodes one result as bytes. A result that is too large to store
// is replaced by the too_large answer.
func (h *DocsHandler) encodeOrTooLarge(name, version string, resp DocsResponse) ([]byte, error) {
	enc, err := h.newEncoded(name, version, resp)
	if err != nil {
		return nil, err
	}
	return enc.join(), nil
}

// newEncoded is encodeOrTooLarge before the parts are joined.
func (h *DocsHandler) newEncoded(name, version string, resp DocsResponse) (*encodedDocs, error) {
	limit := cmp.Or(h.maxEncoded, maxEncodedDocs)
	enc, err := newEncodedDocs(resp, limit)
	if errors.Is(err, errEncodedDocsTooLarge) {
		// The same release will be this large every time, as the sources are fixed.
		resp = DocsResponse{Package: name, Version: version, Reason: docsReasonTooLarge, Modules: []DocModule{}}
		enc, err = newEncodedDocs(resp, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("encode docs: %w", err)
	}
	return enc, nil
}

// maxEncodedDocs caps the encoded docs of one package. The largest known, pulumi-aws,
// encodes to 67 MiB. Encoding holds every module's chunk next to the assembled copy,
// so twice this size is in memory at once, and the container has room for that and no
// more.
const maxEncodedDocs = 96 << 20

// errEncodedDocsTooLarge means a package's encoded docs exceed maxEncodedDocs.
var errEncodedDocsTooLarge = errors.New("docs: encoded docs exceed size limit")

// encodeDocs returns the same bytes as json.Marshal(resp), one module at a time.
// json.Marshal holds the whole response and a buffer that grows by doubling, then
// copies that buffer. For a package with 60 MiB of docs that exceeds the live
// memory of the rest of the extraction. Here each module is released once encoded.
func encodeDocs(resp DocsResponse) ([]byte, error) {
	return encodeDocsWithin(resp, maxEncodedDocs)
}

// encodeDocsWithin is encodeDocs with the size limit as a parameter, so a test can
// reach it without a gigabyte of input.
func encodeDocsWithin(resp DocsResponse, limit int) ([]byte, error) {
	enc, err := newEncodedDocs(resp, limit)
	if err != nil {
		return nil, err
	}
	return enc.join(), nil
}

// encodedDocs is a response encoded one module at a time and not yet joined. The
// parts are the pieces of the same bytes json.Marshal(resp) returns.
type encodedDocs struct {
	// head is the response up to the first module, without the closing "]}".
	head   []byte
	chunks [][]byte
	// length is the length of the joined bytes.
	length int
}

// newEncodedDocs encodes resp one module at a time, and releases each module once
// encoded. It returns errEncodedDocsTooLarge if the joined bytes would pass limit.
func newEncodedDocs(resp DocsResponse, limit int) (*encodedDocs, error) {
	modules := resp.Modules
	resp.Modules = []DocModule{}
	head, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	// Modules is the last field, so head ends with its empty array and the brace.
	head = head[:len(head)-len("]}")]

	if len(head) > limit-len(modules)-len("]}") {
		return nil, errEncodedDocsTooLarge
	}
	chunks := make([][]byte, len(modules))
	size := len(head) + len(modules) + len("]}")
	for i := range modules {
		chunk, err := json.Marshal(&modules[i])
		if err != nil {
			return nil, err
		}
		if len(chunk) > limit-size {
			return nil, errEncodedDocsTooLarge
		}
		chunks[i] = chunk
		size += len(chunk)
		modules[i] = DocModule{}
	}
	// size counts one comma per module, and the joined bytes have one fewer.
	length := size
	if len(modules) > 0 {
		length--
	}
	return &encodedDocs{head: head, chunks: chunks, length: length}, nil
}

// join returns the joined bytes, and releases each chunk as soon as it is copied.
func (e *encodedDocs) join() []byte {
	out := make([]byte, 0, e.length)
	out = append(out, e.head...)
	for i, chunk := range e.chunks {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, chunk...)
		e.chunks[i] = nil
	}
	e.head, e.chunks = nil, nil
	return append(out, "]}"...)
}

// writeTo writes the joined bytes to w, and releases each chunk as soon as it is
// written. Joining them first would hold a second copy of the whole.
func (e *encodedDocs) writeTo(w io.Writer) error {
	head, chunks := e.head, e.chunks
	e.head, e.chunks = nil, nil
	write := func(p []byte) error {
		_, err := w.Write(p)
		return err
	}
	if err := write(head); err != nil {
		return err
	}
	for i, chunk := range chunks {
		if i > 0 {
			if err := write([]byte{','}); err != nil {
				return err
			}
		}
		if err := write(chunk); err != nil {
			return err
		}
		chunks[i] = nil
	}
	return write([]byte("]}"))
}

// docsFailureReason returns the Reason for an extraction failure that will repeat
// for this release, or "" for any other failure.
func docsFailureReason(err error) string {
	switch {
	case errors.Is(err, wheel.ErrNoArtifact):
		return docsReasonNoArtifact
	case errors.Is(err, wheel.ErrTooLarge):
		return docsReasonTooLarge
	}
	return ""
}

// writeReasonText sends the plain-text answer for a release with a Reason. It
// reports false, and writes nothing, if resp has none. The answer can change with
// the next release, so it is held for five minutes, not docsCacheControl's hour.
func writeReasonText(w http.ResponseWriter, resp DocsResponse) bool {
	var why string
	switch resp.Reason {
	case "":
		return false
	case docsReasonTooLarge:
		why = "this release is too large to read"
	default:
		why = "this release has no wheel and no readable Python source"
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprintf(w, "No API documentation for %s %s: %s.\n", resp.Package, resp.Version, why)
	return true
}

// findStubs returns the stub index for a package. Tests replace it through h.stubs.
func (h *DocsHandler) findStubs(ctx context.Context, name, version string) (stubIndex, string) {
	if h.stubs != nil {
		return h.stubs(ctx, name, version)
	}
	return resolveStubs(ctx, h.pypi, pypi.NormalizeName(name), version)
}

// resolveStubs fetches and parses a stub package for the given source package.
// Returns the populated stubIndex and the stub package name used (empty if none).
// All failures are silent — stubs are best-effort enrichment only.
func resolveStubs(ctx context.Context, pypiClient *pypi.Client, pkgName, sourceVersion string) (stubIndex, string) {
	stubPkgName, ok := lookupStubPackage(pkgName)
	if !ok {
		return stubIndex{}, ""
	}

	stubPyPI, err := pypiClient.FetchPackage(ctx, stubPkgName)
	if err != nil {
		log.Printf("stubs: failed to fetch %s metadata: %v", stubPkgName, err)
		return stubIndex{}, ""
	}

	sourceMajor := strings.SplitN(sourceVersion, ".", 2)[0]
	stubVersion := resolveStubVersion(stubPyPI.Releases, sourceMajor)
	if stubVersion == "" {
		log.Printf("stubs: no releases found for %s", stubPkgName)
		return stubIndex{}, ""
	}

	stubPkg, err := fetchStubPackage(ctx, stubPkgName, stubPyPI.Releases, stubVersion)
	if err != nil {
		log.Printf("stubs: failed to extract %s@%s: %v", stubPkgName, stubVersion, err)
		return stubIndex{}, ""
	}

	return buildStubIndex(stubPkg), stubPkgName
}

// hasDocumentedNames reports whether a module has symbols or constants of its own.
func hasDocumentedNames(dm DocModule) bool {
	return len(dm.Functions) > 0 || len(dm.Classes) > 0 || len(dm.Exceptions) > 0 || len(dm.Constants) > 0
}

// isTopLevelSummary reports whether a module with nothing else stays for its
// docstring. A package's top-level module describes the package, so docs.txt keeps
// it. A submodule with only a docstring is mostly noise, such as docutils.languages.*.
func isTopLevelSummary(dm DocModule) bool {
	return dm.Docstring != "" && !strings.Contains(dm.Name, ".")
}

// convertToDocsResponse transforms goopy's model.Package into the API response
// format expected by the frontend.
func convertToDocsResponse(name, version string, pkg *model.Package, stubs stubIndex) DocsResponse {
	var modules []DocModule
	type moduleAliases struct {
		index   int
		aliases []*model.Alias
	}
	var aliases []moduleAliases
	exceptions := exceptionClasses(pkg)
	// published holds the dotted path of every name that an alias can target.
	published := map[string]bool{}

	for i, mod := range pkg.Modules {
		// Each module is released once converted, so the parsed package and the
		// response do not both stay whole until the end.
		pkg.Modules[i] = nil
		for _, a := range mod.Attributes {
			published[mod.Name+"."+a.Name] = true
		}
		for _, t := range mod.TypeAliases {
			published[mod.Name+"."+t.Name] = true
		}
		dm := DocModule{
			Name:       mod.Name,
			Docstring:  firstParagraph(cleanDocstringText(mod.Docstring)),
			Functions:  make([]DocSymbol, 0, len(mod.Functions)),
			Classes:    make([]DocSymbol, 0),
			Exceptions: make([]DocSymbol, 0),
			Constants:  moduleConstants(mod),
		}

		for _, fn := range mod.Functions {
			published[mod.Name+"."+fn.Name] = true
			dm.Functions = append(dm.Functions, convertFunction(fn, stubForFunction(stubs, mod.Name, fn)))
		}

		for _, cls := range mod.Classes {
			published[mod.Name+"."+cls.Name] = true
			sym := convertClass(cls, stubs, mod.Name)
			if exceptions[cls] {
				sym.Kind = "exception"
				dm.Exceptions = append(dm.Exceptions, sym)
			} else {
				dm.Classes = append(dm.Classes, sym)
			}
		}

		// A docstring alone does not keep a module, so a package with nothing else
		// stays unavailable.
		if hasDocumentedNames(dm) || len(mod.Aliases) > 0 || isTopLevelSummary(dm) {
			modules = append(modules, dm)
			if len(mod.Aliases) > 0 {
				aliases = append(aliases, moduleAliases{len(modules) - 1, mod.Aliases})
			}
		}
	}

	// Keep every alias whose target exists, whatever its kind, then drop any module
	// left empty. A target can be a module attribute, which has no symbol here.
	for _, ma := range aliases {
		for _, a := range ma.aliases {
			if published[a.Target] {
				modules[ma.index].Aliases = append(modules[ma.index].Aliases, DocAlias{Name: a.Name, Target: a.Target})
			}
		}
	}
	modules = slices.DeleteFunc(modules, func(dm DocModule) bool {
		return !hasDocumentedNames(dm) && len(dm.Aliases) == 0 && !isTopLevelSummary(dm)
	})

	if modules == nil {
		modules = []DocModule{}
	}

	return DocsResponse{
		Package:   name,
		Version:   version,
		Available: slices.ContainsFunc(modules, func(dm DocModule) bool {
			return hasDocumentedNames(dm) || len(dm.Aliases) > 0
		}),
		Modules:   modules,
	}
}

// originKey returns the dotted path of a re-exported definition in its defining
// module, or "" if the definition is not a re-export.
func originKey(origin, originName, name string) string {
	if origin == "" {
		return ""
	}
	if originName != "" {
		name = originName
	}
	return origin + "." + name
}

// stubForFunction finds a function's stub under its published path, then under
// the path where it is defined. A stub package need not re-export a name the
// same way the source package does.
func stubForFunction(stubs stubIndex, modName string, fn *model.Function) *model.Function {
	if s := stubs.functions[modName+"."+fn.Name]; s != nil {
		return s
	}
	if key := originKey(fn.Origin, fn.OriginName, fn.Name); key != "" {
		return stubs.functions[key]
	}
	return nil
}

func convertFunction(fn *model.Function, stubFn *model.Function) DocSymbol {
	decorators := extractor.FunctionDecorators(fn, stubFn)
	sym := DocSymbol{
		Name:       fn.Name,
		Kind:       "function",
		Docstring:  cleanDocstringText(fn.Docstring),
		Parameters: make([]DocParam, 0, len(fn.Parameters)),
		Origin:     fn.Origin,
		MethodKind: methodKind(fn.IsMethod, decorators),
		Decorators: servedDecorators(decorators),
		Overloads:  overloadSignatures(fn, stubFn),
	}
	// Note: Signature is set after the parameter loop so stub-filled types appear.

	// Build stub parameter lookup by name for O(1) access.
	var stubParams map[string]*model.Parameter
	if stubFn != nil && len(stubFn.Parameters) > 0 {
		stubParams = make(map[string]*model.Parameter, len(stubFn.Parameters))
		for _, sp := range stubFn.Parameters {
			stubParams[sp.Name] = sp
		}
	}

	for _, p := range fn.Parameters {
		dp := DocParam{Name: p.Name}
		if p.Type != nil {
			dp.Type = p.Type.Raw
		} else if p.DocParam != nil && p.DocParam.Type != "" {
			dp.Type = p.DocParam.Type
		} else if sp, ok := stubParams[p.Name]; ok && sp.Type != nil && sp.Type.Raw != "" {
			// No source annotation or docstring type — fall back to stub.
			dp.Type = sp.Type.Raw
		}
		if p.DocParam != nil {
			dp.Description = p.DocParam.Description
		}
		dp.Kind = string(p.Kind)
		dp.Default = p.Default
		sym.Parameters = append(sym.Parameters, dp)
	}

	// Returns: source annotation > docstring > stub.
	if fn.Returns != nil {
		r := &DocReturn{Type: fn.Returns.Raw}
		if fn.Docstring != nil && fn.Docstring.Returns != nil {
			r.Description = fn.Docstring.Returns.Description
		}
		sym.Returns = r
	} else if fn.Docstring != nil && fn.Docstring.Returns != nil && fn.Docstring.Returns.Type != "" {
		sym.Returns = &DocReturn{
			Type:        fn.Docstring.Returns.Type,
			Description: fn.Docstring.Returns.Description,
		}
	} else if stubFn != nil && stubFn.Returns != nil && stubFn.Returns.Raw != "" {
		sym.Returns = &DocReturn{Type: stubFn.Returns.Raw}
	}
	if fn.Docstring != nil && fn.Docstring.Returns != nil && fn.Docstring.Returns.Description != "" {
		if sym.Returns == nil {
			sym.Returns = &DocReturn{}
		}
		sym.Returns.Description = fn.Docstring.Returns.Description
	}

	// Generators document Yields in place of Returns; show it as the return description.
	if fn.Docstring != nil && fn.Docstring.Returns == nil && fn.Docstring.Yields != nil {
		if sym.Returns == nil {
			sym.Returns = &DocReturn{}
		}
		if sym.Returns.Description == "" {
			sym.Returns.Description = fn.Docstring.Yields.Description
		}
	}

	// Build signature after merge so stub-filled types appear in the displayed signature.
	returnType := ""
	if sym.Returns != nil {
		returnType = sym.Returns.Type
	}
	typeParams := fn.TypeParams
	if len(typeParams) == 0 && stubFn != nil {
		typeParams = stubFn.TypeParams
	}
	sym.Signature = functionSignature(fn.IsAsync, fn.Name+typeParamsText(typeParams), sym.Parameters, returnType)

	// Raises: populate from docstring (stubs don't carry raise docs).
	if fn.Docstring != nil && len(fn.Docstring.Raises) > 0 {
		sym.Raises = make([]DocRaise, 0, len(fn.Docstring.Raises))
		for _, r := range fn.Docstring.Raises {
			sym.Raises = append(sym.Raises, DocRaise{
				Type:        r.Type,
				Description: r.Description,
			})
		}
	}

	return sym
}

// methodKind reads how a method is bound from its decorators. A decorator keeps its
// module prefix in the model, as in abc.abstractclassmethod.
func methodKind(isMethod bool, decorators []string) string {
	if !isMethod {
		return ""
	}
	for _, dec := range decorators {
		switch extractor.DecoratorName(dec) {
		case "classmethod", "abstractclassmethod":
			return "classmethod"
		case "staticmethod", "abstractstaticmethod":
			return "staticmethod"
		}
	}
	return ""
}

// servedDecoratorNames maps each decorator with meaning for a caller to its served
// name. A decorator outside this list is mostly a project's own helper.
var servedDecoratorNames = map[string]string{
	"abstractmethod": "abstractmethod", "abstractclassmethod": "abstractmethod",
	"abstractstaticmethod": "abstractmethod", "final": "final", "override": "override",
	"contextmanager": "contextmanager", "asynccontextmanager": "asynccontextmanager",
	"dataclass": "dataclass", "deprecated": "deprecated", "lru_cache": "lru_cache",
	"cache": "cache",
}

// servedDecorators returns the served names of the decorators in decs, in source
// order and without repeats. "cache" is a common name, so a dotted form counts only
// from functools: sqlalchemy's reflection.cache is a project helper.
func servedDecorators(decs []string) []string {
	var out []string
	for _, dec := range decs {
		name, ok := servedDecoratorNames[extractor.DecoratorName(dec)]
		if !ok || slices.Contains(out, name) {
			continue
		}
		if head, _, _ := strings.Cut(dec, "("); name == "cache" && head != "cache" && head != "functools.cache" {
			continue
		}
		out = append(out, name)
	}
	return out
}

// isOverload reports whether fn is itself an @overload. That happens when no
// implementation exists, as in a stub.
func isOverload(fn *model.Function) bool {
	return slices.ContainsFunc(fn.Decorators, func(dec string) bool { return extractor.DecoratorName(dec) == "overload" })
}

// overloadSignatures returns the signatures of fn's overloads, or of its stub's if
// fn has none. An overload that holds the others, because no implementation exists,
// counts as one of them. An overload alone on fn is already its main signature.
func overloadSignatures(fn, stubFn *model.Function) []string {
	owner := fn
	if len(fn.Overloads) == 0 && stubFn != nil && (len(stubFn.Overloads) > 0 || isOverload(stubFn)) {
		owner = stubFn
	}
	overloads := owner.Overloads
	if isOverload(owner) && (owner != fn || len(overloads) > 0) {
		overloads = slices.Concat([]*model.Function{owner}, overloads)
	}
	if len(overloads) == 0 {
		return nil
	}
	out := make([]string, 0, len(overloads))
	for _, o := range overloads {
		out = append(out, overloadSignature(fn.Name, o))
	}
	return out
}

func convertClass(cls *model.Class, stubs stubIndex, modName string) DocSymbol {
	return convertClassAt(cls, stubs, modName+"."+cls.Name, originKey(cls.Origin, cls.OriginName, cls.Name))
}

// convertClassAt converts a class published at path. Its stubs are under path or
// originPath, which is empty for a class that is not a re-export.
func convertClassAt(cls *model.Class, stubs stubIndex, path, originPath string) DocSymbol {
	stubCls := stubs.classes[path]
	if stubCls == nil && originPath != "" {
		stubCls = stubs.classes[originPath]
	}
	sym := DocSymbol{
		Name:       cls.Name,
		Kind:       "class",
		Signature:  buildClassSignature(cls),
		Docstring:  cleanDocstringText(cls.Docstring),
		Origin:     cls.Origin,
		Decorators: servedDecorators(extractor.ClassDecorators(cls, stubCls)),
	}
	// A stub can make a class a dataclass with no decorator on the source class.
	if cls.Dataclass != nil && !slices.Contains(sym.Decorators, "dataclass") {
		sym.Decorators = append(sym.Decorators, "dataclass")
	}

	// A member's stub is under the class's published path or under its origin.
	stubForMember := func(member string) *model.Function {
		if s := stubs.functions[path+"."+member]; s != nil {
			return s
		}
		if originPath != "" {
			return stubs.functions[originPath+"."+member]
		}
		return nil
	}

	// Constructor parameters; empty slice (not null) so JSON matches the type.
	sym.Parameters = make([]DocParam, 0)
	if cls.Constructor != nil {
		ctor := convertFunction(cls.Constructor, stubForMember("__init__"))
		sym.Parameters = ctor.Parameters
		sym.Overloads = ctor.Overloads
	}

	if len(cls.Methods) > 0 {
		sym.Methods = make([]DocSymbol, 0, len(cls.Methods))
		for _, m := range cls.Methods {
			sym.Methods = append(sym.Methods, convertFunction(m, stubForMember(m.Name)))
		}
	}

	for _, n := range cls.Classes {
		// The extractor keeps a mangled __Name, but no caller can name it.
		if strings.HasPrefix(n.Name, "_") {
			continue
		}
		nestedOrigin := ""
		if originPath != "" {
			nestedOrigin = originPath + "." + n.Name
		}
		sym.Classes = append(sym.Classes, convertClassAt(n, stubs, path+"."+n.Name, nestedOrigin))
	}

	sym.Attributes = make([]DocAttribute, 0, len(cls.Attributes))
	for _, a := range cls.Attributes {
		if isDunder(a.Name) {
			continue
		}
		attr := DocAttribute{
			Name:        a.Name,
			Description: cleanDocstringText(a.Docstring),
			IsProperty:  a.IsProperty,
			Writable:    a.Writable,
		}
		// An __init__ assignment holds an expression, not a default.
		if !a.Instance {
			attr.Default, attr.DefaultDigest = servedDefault(a.Value)
		}
		if a.Type != nil {
			attr.Type = a.Type.Raw
		}
		sym.Attributes = append(sym.Attributes, attr)
	}

	return sym
}

// isDunder reports whether name has the form __name__. A mangled __name is not one.
func isDunder(name string) bool {
	return len(name) > 4 && strings.HasPrefix(name, "__") && strings.HasSuffix(name, "__")
}

// maxDefaultRunes caps an attribute default in API output, ellipsis included.
const maxDefaultRunes = 120

// truncateDefault shortens a long default on a rune boundary.
func truncateDefault(s string) string {
	if utf8.RuneCountInString(s) <= maxDefaultRunes {
		return s
	}
	return string([]rune(s)[:maxDefaultRunes-1]) + "…"
}

// servedDefault returns a value as the API serves it, with a digest of the full
// value if it was cut.
func servedDefault(value string) (shown, digest string) {
	shown = truncateDefault(value)
	if shown != value {
		sum := sha256.Sum256([]byte(value))
		digest = hex.EncodeToString(sum[:8])
	}
	return shown, digest
}

// moduleConstants lists the attributes of mod that are constants, then its
// "type X = ..." aliases.
func moduleConstants(mod *model.Module) []DocConstant {
	var out []DocConstant
	for _, a := range mod.Attributes {
		c := DocConstant{Name: a.Name, Description: cleanDocstringText(a.Docstring)}
		if a.Type != nil {
			c.Type = a.Type.Raw
		}
		if isConstant(a.Name, c.Type, a.Value) {
			c.Default, c.DefaultDigest = servedDefault(a.Value)
			out = append(out, c)
		}
	}
	for _, t := range mod.TypeAliases {
		c := DocConstant{Name: t.Name, Type: "TypeAlias"}
		if t.Value != nil {
			c.Default, c.DefaultDigest = servedDefault(t.Value.Raw)
		}
		out = append(out, c)
	}
	return out
}

// typingGenerics lists the names whose subscript makes a value a type, as in
// Union[int, str]. A module path before the name is ignored.
var typingGenerics = map[string]bool{
	"Annotated": true, "AsyncIterable": true, "AsyncIterator": true, "Awaitable": true,
	"Callable": true, "ClassVar": true, "Collection": true, "Container": true,
	"Coroutine": true, "DefaultDict": true, "Deque": true, "Dict": true, "Final": true,
	"FrozenSet": true, "Generator": true, "Iterable": true, "Iterator": true, "List": true,
	"Literal": true, "Mapping": true, "MutableMapping": true, "MutableSequence": true,
	"MutableSet": true, "Optional": true, "Sequence": true, "Set": true, "Tuple": true,
	"Type": true, "Union": true,
	"dict": true, "frozenset": true, "list": true, "set": true, "tuple": true, "type": true,
}

// isConstant reports whether a module attribute is API a reader can use: an
// ALL_CAPS name, a TypeAlias annotation, or a CamelCase name for a typing generic.
// Most other attributes count as public only because their module has no __all__.
// Dunders and type parameters are never constants, whatever their name looks like,
// so T = TypeVar("T") is out.
func isConstant(name, typ, value string) bool {
	if isDunder(name) {
		return false
	}
	if callee, _, isCall := strings.Cut(value, "("); isCall {
		switch callee[strings.LastIndex(callee, ".")+1:] {
		case "TypeVar", "TypeVarTuple", "ParamSpec", "NewType":
			return false
		}
	}
	if name == strings.ToUpper(name) && name != strings.ToLower(name) {
		return true
	}
	annotation := strings.Trim(typ, `"'`)
	if annotation[strings.LastIndex(annotation, ".")+1:] == "TypeAlias" {
		return true
	}
	first, _ := utf8.DecodeRuneInString(name)
	if !unicode.IsUpper(first) || strings.Contains(name, "_") {
		return false
	}
	head, _, isSubscript := strings.Cut(value, "[")
	return isSubscript && typingGenerics[head[strings.LastIndex(head, ".")+1:]]
}

// firstParagraph returns the first paragraph of docstring prose. A reStructuredText
// title or directive is not a paragraph. Many modules open with their own path and
// an underline, or with a line like ".. currentmodule:: x", so the paragraph after
// it is the one that says something.
func firstParagraph(text string) string {
	var para []string
	inDirective := false
	for raw := range strings.Lines(text) {
		line := strings.TrimSpace(raw)
		if len(para) == 0 && strings.HasPrefix(line, ".. ") {
			inDirective = true
			continue
		}
		if inDirective && (line == "" || !isFlushLeft(raw)) {
			continue
		}
		inDirective = false
		switch {
		case line == "":
			if len(para) > 0 {
				return strings.Join(para, "\n")
			}
		case isRSTAdornment(line) && len(para) <= 1:
			para = nil
		default:
			para = append(para, line)
		}
	}
	return strings.Join(para, "\n")
}

// isRSTAdornment reports whether line is a reStructuredText title's overline or
// underline: three or more of one punctuation character.
func isRSTAdornment(line string) bool {
	return len(line) >= 3 && strings.ContainsRune("=-~^\"'`#*+:._", rune(line[0])) &&
		strings.Trim(line, line[:1]) == ""
}

// functionSignature renders a def line from merged parameters, with the "*", "**"
// and "/" that each parameter's kind implies. Main signatures and overloads both
// come through here, so they cannot disagree about how a parameter list reads.
func functionSignature(isAsync bool, name string, params []DocParam, returnType string) string {
	kind := func(i int) model.ParamKind { return model.ParamKind(params[i].Kind) }
	parts := make([]string, 0, len(params)+2)
	star := slices.ContainsFunc(params, func(p DocParam) bool { return model.ParamKind(p.Kind) == model.ParamVarPositional })
	for i, p := range params {
		if i > 0 && kind(i-1) == model.ParamPositionalOnly && kind(i) != model.ParamPositionalOnly {
			parts = append(parts, "/")
		}
		prefix := ""
		switch kind(i) {
		case model.ParamKeywordOnly:
			if !star {
				parts = append(parts, "*")
				star = true
			}
		case model.ParamVarPositional:
			prefix = "*"
		case model.ParamVarKeyword:
			prefix = "**"
		}
		parts = append(parts, paramText(prefix+p.Name, p.Type, p.Default))
	}
	if n := len(params); n > 0 && kind(n-1) == model.ParamPositionalOnly {
		parts = append(parts, "/")
	}
	return joinSignature(isAsync, name, parts, returnType)
}

// overloadSignature renders one @overload under the name it is published as. It
// uses the overload's own annotations: a docstring describes the implementation.
func overloadSignature(name string, o *model.Function) string {
	params := make([]DocParam, len(o.Parameters))
	for i, p := range o.Parameters {
		params[i] = DocParam{Name: p.Name, Kind: string(p.Kind), Type: typeRaw(p.Type), Default: p.Default}
	}
	return functionSignature(o.IsAsync, name+typeParamsText(o.TypeParams), params, typeRaw(o.Returns))
}

func typeRaw(t *model.TypeExpr) string {
	if t == nil {
		return ""
	}
	return t.Raw
}

func paramText(name, typ, def string) string {
	if typ != "" {
		name += ": " + typ
	}
	if def != "" {
		name += " = " + def
	}
	return name
}

func joinSignature(isAsync bool, name string, params []string, returnType string) string {
	var b strings.Builder
	if isAsync {
		b.WriteString("async ")
	}
	b.WriteString("def ")
	b.WriteString(name)
	b.WriteByte('(')
	b.WriteString(strings.Join(params, ", "))
	b.WriteByte(')')
	if returnType != "" {
		b.WriteString(" -> ")
		b.WriteString(returnType)
	}
	return b.String()
}

// typeParamsText renders PEP 695 type parameters as "[T: int, *Ts, **P, V = str]",
// or "" for none.
func typeParamsText(params []*model.TypeParam) string {
	if len(params) == 0 {
		return ""
	}
	parts := make([]string, len(params))
	for i, p := range params {
		s := p.Name
		switch p.Kind {
		case model.TypeParamTuple:
			s = "*" + s
		case model.TypeParamSpec:
			s = "**" + s
		}
		if p.Bound != "" {
			s += ": " + p.Bound
		}
		if p.Default != "" {
			s += " = " + p.Default
		}
		parts[i] = s
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func buildClassSignature(cls *model.Class) string {
	var b strings.Builder
	b.WriteString("class ")
	b.WriteString(cls.Name)
	b.WriteString(typeParamsText(cls.TypeParams))
	if len(cls.BaseClasses) > 0 {
		b.WriteByte('(')
		for i, base := range cls.BaseClasses {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(base.Name)
		}
		b.WriteByte(')')
	}
	return b.String()
}

// structuredSections lists the section names the API returns as structured
// data (params, returns, raises, yields). cleanDocstringText removes them from
// the prose. Every other section, such as Examples or Notes, stays.
var structuredSections = map[string]bool{
	"args": true, "arguments": true, "parameters": true, "params": true,
	"other parameters": true, "returns": true, "return": true,
	"raises": true, "raise": true, "yields": true, "yield": true,
}

// cleanDocstringText returns the docstring prose with the sections removed
// that the API renders as structured data. All other text stays in order.
func cleanDocstringText(ds *model.Docstring) string {
	if ds == nil {
		return ""
	}
	lines := strings.Split(ds.Text, "\n")
	var removed []bool
	switch ds.Style {
	case model.DocstringGoogle:
		removed = markGoogleRemovals(lines)
	case model.DocstringNumpy:
		removed = markNumpyRemovals(lines)
	case model.DocstringSphinx:
		removed = markSphinxRemovals(lines)
	default:
		return strings.TrimSpace(ds.Text)
	}

	// Rebuild the text. A blank line that directly follows another blank line
	// across a removal is dropped, so a removal never leaves 3+ newlines.
	out := make([]string, 0, len(lines))
	removedSinceEmit := false
	for i, line := range lines {
		if removed[i] {
			removedSinceEmit = true
			continue
		}
		if removedSinceEmit && strings.TrimSpace(line) == "" &&
			len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
			continue
		}
		removedSinceEmit = false
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// unmarkTrailingBlanks keeps blank lines at the end of a removed span, so the
// gap between the removed section and the next text survives.
func unmarkTrailingBlanks(lines []string, removed []bool, start, end int) {
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	for k := start; k < end; k++ {
		removed[k] = true
	}
}

func isFlushLeft(line string) bool {
	return line != "" && line[0] != ' ' && line[0] != '\t'
}

func isGoogleHeader(line string) bool {
	return isFlushLeft(line) && strings.HasSuffix(line, ":") &&
		isGoogleSection(strings.TrimSuffix(line, ":"))
}

// markGoogleRemovals marks structured sections. A section runs from its
// flush-left header to the next flush-left header, or to the next flush-left
// non-blank line that follows a blank line.
func markGoogleRemovals(lines []string) []bool {
	removed := make([]bool, len(lines))
	for i := 0; i < len(lines); i++ {
		t := strings.TrimRight(lines[i], " \t")
		if !isGoogleHeader(t) || !structuredSections[strings.ToLower(strings.TrimSuffix(t, ":"))] {
			continue
		}
		j := i + 1
		sawBlank := false
		for ; j < len(lines); j++ {
			l := strings.TrimRight(lines[j], " \t")
			if l == "" {
				sawBlank = true
				continue
			}
			if isFlushLeft(l) && (isGoogleHeader(l) || sawBlank) {
				break
			}
		}
		unmarkTrailingBlanks(lines, removed, i, j)
		i = j - 1
	}
	return removed
}

func isNumpyUnderline(line string) bool {
	t := strings.TrimSpace(line)
	return len(t) >= 3 && strings.Trim(t, "-") == ""
}

// markNumpyRemovals marks structured sections. A section runs from a
// name-plus-dashes pair to the next name-plus-dashes pair.
func markNumpyRemovals(lines []string) []bool {
	removed := make([]bool, len(lines))
	isHeader := func(i int) bool {
		return i+1 < len(lines) && strings.TrimSpace(lines[i]) != "" && isNumpyUnderline(lines[i+1])
	}
	for i := 0; i < len(lines); i++ {
		if !isHeader(i) || !structuredSections[strings.ToLower(strings.TrimSpace(lines[i]))] {
			continue
		}
		j := i + 2
		for j < len(lines) && !isHeader(j) {
			j++
		}
		unmarkTrailingBlanks(lines, removed, i, j)
		i = j - 1
	}
	return removed
}

// markSphinxRemovals marks each field line and its indented continuation lines.
func markSphinxRemovals(lines []string) []bool {
	removed := make([]bool, len(lines))
	for i := 0; i < len(lines); i++ {
		if !sphinxFieldRe.MatchString(strings.TrimSpace(lines[i])) {
			continue
		}
		removed[i] = true
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" && !isFlushLeft(lines[i+1]) {
			i++
			removed[i] = true
		}
	}
	return removed
}

// sphinxFieldRe matches a Sphinx field list line such as ":param x:" or
// ":raises ValueError:". Inline roles like ":class:`Foo`" do not match.
var sphinxFieldRe = regexp.MustCompile(
	`^:(param|parameter|arg|argument|key|keyword|type|returns?|rtype|raises?|except|exception|var|ivar|cvar|meta)\b[^:]*:`,
)

func isGoogleSection(word string) bool {
	switch word {
	case "Args", "Arguments", "Parameters", "Params", "Other Parameters",
		"Returns", "Return", "Raises", "Raise",
		"Note", "Notes", "Example", "Examples",
		"Attributes", "Yields", "Yield", "Todo",
		"References", "See Also", "Warnings", "Warns":
		return true
	}
	return false
}

// baseSegment returns the last dotted segment of a base class, without type
// arguments: "errors.Base[T]" gives "Base".
func baseSegment(base string) string {
	base, _, _ = strings.Cut(base, "[")
	return base[strings.LastIndex(base, ".")+1:]
}

// isExceptionName reports whether a base class name is an exception by its name.
// The builtins in the switch are the ones that do not follow the suffix rule.
func isExceptionName(base string) bool {
	segment := baseSegment(base)
	switch segment {
	case "BaseExceptionGroup", "ExceptionGroup", "KeyboardInterrupt", "StopIteration", "StopAsyncIteration":
		return true
	}
	return strings.HasSuffix(segment, "Error") || strings.HasSuffix(segment, "Exception") ||
		strings.HasSuffix(segment, "Warning") || strings.HasSuffix(segment, "Exit")
}

// exceptionClasses returns the classes of pkg that inherit from an exception. A
// plain base name is looked up in the module that defines the class, which for a
// copied class is its Origin. A base that is not in the output stays unknown: its
// class is an exception only if the base's own name says so.
func exceptionClasses(pkg *model.Package) map[*model.Class]bool {
	byPath := map[string]*model.Class{}
	aliases := map[string]string{}
	for _, mod := range pkg.Modules {
		for _, cls := range mod.Classes {
			byPath[mod.Name+"."+cls.Name] = cls
			if key := originKey(cls.Origin, cls.OriginName, cls.Name); key != "" {
				byPath[key] = cls
			}
		}
		for _, a := range mod.Aliases {
			aliases[mod.Name+"."+a.Name] = a.Target
		}
	}

	// bases holds the classes in the output that each class inherits from.
	bases := map[*model.Class][]*model.Class{}
	exceptions := map[*model.Class]bool{}
	for _, mod := range pkg.Modules {
		for _, cls := range mod.Classes {
			scope := mod.Name
			if cls.Origin != "" {
				scope = cls.Origin
			}
			for _, base := range cls.BaseClasses {
				if isExceptionName(base.Name) {
					exceptions[cls] = true
				}
				// A dotted base names another module, which this data cannot resolve.
				name, _, _ := strings.Cut(base.Name, "[")
				if strings.Contains(name, ".") {
					continue
				}
				path := scope + "." + name
				if target, ok := aliases[path]; ok {
					path = target
				}
				if parent := byPath[path]; parent != nil {
					bases[cls] = append(bases[cls], parent)
				}
			}
		}
	}

	for changed := true; changed; {
		changed = false
		for cls, parents := range bases {
			if !exceptions[cls] && slices.ContainsFunc(parents, func(p *model.Class) bool { return exceptions[p] }) {
				exceptions[cls] = true
				changed = true
			}
		}
	}
	return exceptions
}

// GetText handles GET /api/packages/{name}/docs.txt[?prefix=].
func (h *DocsHandler) GetText(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}

	resp, _, err := h.fetchDocs(r.Context(), name)
	if err != nil {
		switch {
		case errors.Is(err, ErrDocsPackageNotFound):
			http.Error(w, "package not found", http.StatusNotFound)
		default:
			http.Error(w, "documentation extraction failed", http.StatusBadGateway)
		}
		return
	}

	if writeReasonText(w, resp) {
		return
	}

	prefix := r.URL.Query().Get("prefix")
	body := textfmt.FormatDocs(docsInputFrom(resp), prefix)

	w.Header().Set("Cache-Control", docsCacheControl)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

// docsInputFrom converts the JSON-shaped DocsResponse into the textfmt input
// shape. Defined here so textfmt does not need to import the handler package.
func docsInputFrom(d DocsResponse) *textfmt.DocsInput {
	out := &textfmt.DocsInput{
		Package:     d.Package,
		Version:     d.Version,
		Available:   d.Available,
		StubPackage: d.StubPackage,
	}
	for _, m := range d.Modules {
		mod := textfmt.DocModuleInput{Name: m.Name, Docstring: m.Docstring}
		for _, c := range m.Constants {
			mod.Constants = append(mod.Constants, constantInputFrom(c))
		}
		for _, a := range m.Aliases {
			mod.Aliases = append(mod.Aliases, textfmt.DocAliasInput{Name: a.Name, Target: a.Target})
		}
		for _, fn := range m.Functions {
			mod.Functions = append(mod.Functions, docSymbolFrom(fn))
		}
		for _, cls := range m.Classes {
			mod.Classes = append(mod.Classes, docSymbolFrom(cls))
		}
		for _, exc := range m.Exceptions {
			mod.Exceptions = append(mod.Exceptions, docSymbolFrom(exc))
		}
		out.Modules = append(out.Modules, mod)
	}
	return out
}

func docSymbolFrom(s DocSymbol) textfmt.DocSymbolInput {
	out := textfmt.DocSymbolInput{
		Name:      s.Name,
		Kind:      s.Kind,
		Signature: s.Signature,
		Docstring: s.Docstring,
		Origin:    s.Origin,

		MethodKind: s.MethodKind,
		Decorators: s.Decorators,
		Overloads:  s.Overloads,
	}
	for _, p := range s.Parameters {
		out.Parameters = append(out.Parameters, textfmt.DocParamInput{
			Name: p.Name, Type: p.Type, Description: p.Description, Kind: p.Kind, Default: p.Default,
		})
	}
	if s.Returns != nil {
		out.Returns = &textfmt.DocReturnInput{Type: s.Returns.Type, Description: s.Returns.Description}
	}
	for _, r := range s.Raises {
		out.Raises = append(out.Raises, textfmt.DocRaiseInput{Type: r.Type, Description: r.Description})
	}
	for _, m := range s.Methods {
		out.Methods = append(out.Methods, docSymbolFrom(m))
	}
	for _, c := range s.Classes {
		out.Classes = append(out.Classes, docSymbolFrom(c))
	}
	for _, a := range s.Attributes {
		out.Attributes = append(out.Attributes, attributeInputFrom(a))
	}
	return out
}

func attributeInputFrom(a DocAttribute) textfmt.DocAttributeInput {
	return textfmt.DocAttributeInput{
		Name: a.Name, Type: a.Type, Default: a.Default, Description: a.Description,
		IsProperty: a.IsProperty, Writable: a.Writable,
	}
}

func constantInputFrom(c DocConstant) textfmt.DocAttributeInput {
	return textfmt.DocAttributeInput{Name: c.Name, Type: c.Type, Default: c.Default, Description: c.Description}
}

// GetSymbol handles GET /api/packages/{name}/docs/{symbol}.txt.
//
// The {symbol} param captures the dotted path including the .txt extension
// (e.g. "Client.get.txt"). The handler strips the extension, then tries
// each module name as a candidate prefix to form the full dotted path
// understood by textfmt.FormatSymbol. If the symbol path is already module-
// qualified (e.g. "httpx.Client"), that's tried as-is too.
//
// An alias whose target has no block, such as a module attribute, answers with
// its own name and target. A symbol with a block always wins over such an alias.
func (h *DocsHandler) GetSymbol(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}
	symbolPath := chi.URLParam(r, "symbol")
	if symbolPath == "" {
		http.Error(w, "symbol required", http.StatusBadRequest)
		return
	}

	// Strip .txt extension from the captured symbol.
	symbolPath = strings.TrimSuffix(symbolPath, ".txt")

	resp, _, err := h.fetchDocs(r.Context(), name)
	if err != nil {
		switch {
		case errors.Is(err, ErrDocsPackageNotFound):
			http.Error(w, "package not found", http.StatusNotFound)
		default:
			http.Error(w, "documentation extraction failed", http.StatusBadGateway)
		}
		return
	}

	input := docsInputFrom(resp)

	// Try each module name as a candidate prefix.
	for _, mod := range input.Modules {
		full := mod.Name + "." + symbolPath
		if out, ok := textfmt.FormatSymbol(input, full); ok {
			h.writeSymbolText(w, out)
			return
		}
	}

	// Fall back: maybe the path is already module-qualified.
	if out, ok := textfmt.FormatSymbol(input, symbolPath); ok {
		h.writeSymbolText(w, out)
		return
	}

	if out, ok := textfmt.FormatAlias(input, symbolPath); ok {
		h.writeSymbolText(w, out)
		return
	}
	for _, mod := range input.Modules {
		if out, ok := textfmt.FormatAlias(input, mod.Name+"."+symbolPath); ok {
			h.writeSymbolText(w, out)
			return
		}
	}

	http.Error(w, "symbol not found", http.StatusNotFound)
}

func (h *DocsHandler) writeSymbolText(w http.ResponseWriter, body string) {
	w.Header().Set("Cache-Control", docsCacheControl)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

// GetSymbols handles GET /api/packages/{name}/symbols.txt[?q=&kind=&limit=].
func (h *DocsHandler) GetSymbols(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}

	resp, _, err := h.fetchDocs(r.Context(), name)
	if err != nil {
		switch {
		case errors.Is(err, ErrDocsPackageNotFound):
			http.Error(w, "package not found", http.StatusNotFound)
		default:
			http.Error(w, "documentation extraction failed", http.StatusBadGateway)
		}
		return
	}

	if writeReasonText(w, resp) {
		return
	}

	q := r.URL.Query().Get("q")
	kind := r.URL.Query().Get("kind")
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, perr := strconv.Atoi(raw); perr == nil {
			limit = n
		}
	}
	if limit > 500 {
		limit = 500
	}
	if limit <= 0 {
		limit = 100
	}

	body := textfmt.FormatSymbols(docsInputFrom(resp), q, kind, limit)

	w.Header().Set("Cache-Control", docsCacheControl)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

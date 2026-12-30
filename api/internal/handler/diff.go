package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/enrichment"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/safego"
	"github.com/pypx/api/internal/textfmt"
)

// jsonBytes encodes v as JSON bytes.
func jsonBytes(v any) ([]byte, error) {
	return json.Marshal(v)
}

// validateDiffParams checks that from and to are provided and that from < to.
// Returns an error message on failure (empty string on success).
func validateDiffParams(from, to string) string {
	if from == "" || to == "" {
		return "both from and to are required"
	}
	if err := pypi.ValidateVersion(from); err != nil {
		return "invalid from version"
	}
	if err := pypi.ValidateVersion(to); err != nil {
		return "invalid to version"
	}
	if enrichment.Compare(from, to) >= 0 {
		return "from must be older than to"
	}
	return ""
}

const apiDiffCap = 200

// DiffHandler serves /api/packages/{name}/diff.txt — three independent
// best-effort sections (changelog slice, dep changes, api changes) assembled
// into one markdown document.
type DiffHandler struct {
	pypi      *pypi.Client
	cache     cache.Cacher
	docs      *DocsHandler
	changelog *ChangelogHandler
	pkg       *PackageHandler
}

// NewDiffHandler creates a DiffHandler.
func NewDiffHandler(pypiClient *pypi.Client, c cache.Cacher, docs *DocsHandler, cl *ChangelogHandler, pkg *PackageHandler) *DiffHandler {
	return &DiffHandler{pypi: pypiClient, cache: c, docs: docs, changelog: cl, pkg: pkg}
}

// buildResult is the outcome of build: either a populated DiffInput or an HTTP
// error to return to the caller.
type buildResult struct {
	in     *textfmt.DiffInput
	status int
	errMsg string

	// transient is true when a section is missing for a reason that may pass: an
	// upstream failed or timed out. Such a diff is served but never stored or
	// marked immutable. A section that is missing because the package has no
	// changelog is final and does not set it.
	transient bool
}

// build assembles a DiffInput for name between from and to. It validates that
// both versions exist and fans out the three best-effort sections concurrently.
// On validation/fetch error it returns a non-nil errMsg with the appropriate
// HTTP status code.
func (h *DiffHandler) build(ctx context.Context, name, from, to string) buildResult {
	pkgResp, fresh, err := h.pkg.fetchPackageWithReleases(ctx, name)
	if err != nil {
		if errors.Is(err, pypi.ErrNotFound) {
			return buildResult{status: http.StatusNotFound, errMsg: "package not found"}
		}
		return buildResult{status: http.StatusBadGateway, errMsg: "failed to fetch package"}
	}
	if _, ok := pkgResp.Releases[from]; !ok {
		return buildResult{status: http.StatusBadRequest, errMsg: "from version does not exist: " + from}
	}
	if _, ok := pkgResp.Releases[to]; !ok {
		return buildResult{status: http.StatusBadRequest, errMsg: "to version does not exist: " + to}
	}

	// Fan out three best-effort fetches. Each section starts as unavailable, so
	// a goroutine that panics reads as a failed section, not as "no changes".
	const sectionPanicked = "fetch error"
	in := &textfmt.DiffInput{
		Package:               name,
		From:                  from,
		To:                    to,
		ChangelogUnavailable:  sectionPanicked,
		DepChangesUnavailable: sectionPanicked,
		APIChangesUnavailable: sectionPanicked,
	}
	var wg sync.WaitGroup
	wg.Add(3)

	safego.Go("diff.changelog", func() {
		defer wg.Done()
		entries, unavailable := h.changelog.fetchChangelogSlice(ctx, name, from, to)
		in.ChangelogUnavailable = unavailable
		if unavailable == "" {
			in.Changelog = entries
		}
	})

	safego.Go("diff.deps", func() {
		defer wg.Done()
		dd, unavailable := h.fetchDepDiff(ctx, name, from, to)
		in.DepChangesUnavailable = unavailable
		if unavailable == "" {
			in.DepChanges = dd
		}
	})

	safego.Go("diff.api", func() {
		defer wg.Done()
		ad, unavailable := h.fetchAPIDiff(ctx, name, from, to)
		in.APIChangesUnavailable = unavailable
		if unavailable == "" {
			in.APIChanges = ad
		}
	})

	wg.Wait()

	// A section left unavailable because an upstream failed, timed out or the
	// section panicked may answer on a later try. Only a package that has no
	// changelog is final.
	transient := !fresh || in.ChangelogUnavailable == changelogFetchError ||
		in.DepChangesUnavailable != "" ||
		in.APIChangesUnavailable != ""
	return buildResult{in: in, transient: transient}
}

// diffCacheControl is the header for a diff, and whether to store it: a diff
// whose sections all answered never changes, so it is stored and marked
// immutable; one with a section that failed for a passing reason is neither,
// and is asked for again soon.
func diffCacheControl(res buildResult) (header string, store bool) {
	if res.transient {
		return "public, max-age=300", false
	}
	return "public, max-age=31536000, immutable", true
}

// Get handles GET /api/packages/{name}/diff.txt?from=&to=.
func (h *DiffHandler) Get(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}

	from := strings.TrimSpace(r.URL.Query().Get("from"))
	to := strings.TrimSpace(r.URL.Query().Get("to"))
	if errMsg := validateDiffParams(from, to); errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}

	cacheKey := DiffTextKey(name, from, to)
	if data, _, cerr := h.cache.Get(cacheKey, 0); cerr == nil && data != nil {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(data) //nolint:errcheck
		return
	}

	res := h.build(r.Context(), name, from, to)
	if res.errMsg != "" {
		http.Error(w, res.errMsg, res.status)
		return
	}

	body := textfmt.FormatDiff(res.in)
	cacheControl, store := diffCacheControl(res)
	if store {
		h.cache.Set(cacheKey, []byte(body), 0) //nolint:errcheck
	}

	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

// GetJSON handles GET /api/packages/{name}/diff?from=&to= — same assembly as
// Get but returns the DiffInput struct as JSON.
func (h *DiffHandler) GetJSON(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}

	from := strings.TrimSpace(r.URL.Query().Get("from"))
	to := strings.TrimSpace(r.URL.Query().Get("to"))
	if errMsg := validateDiffParams(from, to); errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}

	cacheKey := DiffJSONKey(name, from, to)
	if data, _, cerr := h.cache.Get(cacheKey, 0); cerr == nil && data != nil {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("Content-Type", "application/json")
		w.Write(data) //nolint:errcheck
		return
	}

	res := h.build(r.Context(), name, from, to)
	if res.errMsg != "" {
		http.Error(w, res.errMsg, res.status)
		return
	}

	encoded, err := jsonBytes(diffResponse(res.in))
	if err != nil {
		http.Error(w, "encoding error", http.StatusInternalServerError)
		return
	}
	cacheControl, store := diffCacheControl(res)
	if store {
		h.cache.Set(cacheKey, encoded, 0) //nolint:errcheck
	}

	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

// fetchDepDiff fetches per-version requires_dist and computes the diff.
func (h *DiffHandler) fetchDepDiff(ctx context.Context, name, from, to string) (textfmt.DepDiff, string) {
	type result struct {
		deps []enrichment.Dependency
		err  error
	}
	fromCh := make(chan result, 1)
	toCh := make(chan result, 1)

	// Each goroutine sends exactly one result even if it panics, because the
	// caller blocks on both channels.
	safego.Go("diff.deps.from", func() {
		res := result{err: safego.ErrPanicked}
		defer func() { fromCh <- res }()
		resp, err := h.pypi.FetchPackageAtVersion(ctx, name, from)
		if err != nil {
			res = result{nil, err}
			return
		}
		tree := enrichment.ParseDependencies(resp.Info.RequiresDist)
		res = result{tree.Required, nil}
	})
	safego.Go("diff.deps.to", func() {
		res := result{err: safego.ErrPanicked}
		defer func() { toCh <- res }()
		resp, err := h.pypi.FetchPackageAtVersion(ctx, name, to)
		if err != nil {
			res = result{nil, err}
			return
		}
		tree := enrichment.ParseDependencies(resp.Info.RequiresDist)
		res = result{tree.Required, nil}
	})

	fromRes := <-fromCh
	toRes := <-toCh
	if fromRes.err != nil {
		return textfmt.DepDiff{}, "could not fetch metadata for " + from
	}
	if toRes.err != nil {
		return textfmt.DepDiff{}, "could not fetch metadata for " + to
	}

	// A requirement is identified by its normalized project name and marker:
	// pandas lists numpy twice and tzdata twice, one entry per marker.
	index := func(deps []enrichment.Dependency) map[string]string {
		m := make(map[string]string, len(deps))
		for _, d := range deps {
			label := enrichment.NormalizeName(d.Name)
			if d.Marker != "" {
				label += " ; " + d.Marker
			}
			m[label] = d.Constraint
		}
		return m
	}
	fromMap := index(fromRes.deps)
	toMap := index(toRes.deps)

	var dd textfmt.DepDiff
	for n := range toMap {
		if _, ok := fromMap[n]; !ok {
			dd.Added = append(dd.Added, n)
		}
	}
	for n := range fromMap {
		if _, ok := toMap[n]; !ok {
			dd.Removed = append(dd.Removed, n)
		}
	}
	for n, fromC := range fromMap {
		if toC, ok := toMap[n]; ok && toC != fromC {
			dd.Bumped = append(dd.Bumped, textfmt.DepBump{Name: n, FromConstraint: fromC, ToConstraint: toC})
		}
	}
	sort.Strings(dd.Added)
	sort.Strings(dd.Removed)
	sort.Slice(dd.Bumped, func(i, j int) bool { return dd.Bumped[i].Name < dd.Bumped[j].Name })
	return dd, ""
}

// fetchAPIDiff extracts docs for both versions and computes the symbol-level diff.
func (h *DiffHandler) fetchAPIDiff(ctx context.Context, name, from, to string) (textfmt.APIDiff, string) {
	type result struct {
		resp DocsResponse
		err  error
	}
	fromCh := make(chan result, 1)
	toCh := make(chan result, 1)

	safego.Go("diff.api.from", func() {
		res := result{err: safego.ErrPanicked}
		defer func() { fromCh <- res }()
		resp, _, err := h.docs.fetchDocsAtVersion(ctx, name, from)
		res = result{resp, err}
	})
	safego.Go("diff.api.to", func() {
		res := result{err: safego.ErrPanicked}
		defer func() { toCh <- res }()
		resp, _, err := h.docs.fetchDocsAtVersion(ctx, name, to)
		res = result{resp, err}
	})

	fromRes := <-fromCh
	toRes := <-toCh
	switch {
	case fromRes.err != nil && toRes.err != nil:
		return textfmt.APIDiff{}, "could not extract docs for either version"
	case fromRes.err != nil:
		return textfmt.APIDiff{}, "could not extract docs for " + from
	case toRes.err != nil:
		return textfmt.APIDiff{}, "could not extract docs for " + to
	}

	fromSyms := flattenSymbols(fromRes.resp)
	toSyms := flattenSymbols(toRes.resp)
	fromTargets := aliasTargets(fromRes.resp)
	toTargets := aliasTargets(toRes.resp)

	var ad textfmt.APIDiff
	for path := range toSyms {
		if _, ok := fromSyms[path]; !ok {
			ad.Added = append(ad.Added, path)
		}
	}
	for path := range fromSyms {
		if _, ok := toSyms[path]; !ok {
			ad.Removed = append(ad.Removed, path)
		}
	}
	for path, fromSig := range fromSyms {
		toSig, ok := toSyms[path]
		if !ok {
			continue
		}
		// An alias that keeps its name and moves to another target changed, even if
		// both targets have the same signature.
		fromTarget, toTarget := fromTargets[path], toTargets[path]
		if fromTarget != "" && toTarget != "" && fromTarget != toTarget {
			fromSig, toSig = aliasSignature(fromTarget), aliasSignature(toTarget)
		}
		if toSig != fromSig {
			ad.Changed = append(ad.Changed, textfmt.APIChange{Path: path, FromSig: fromSig, ToSig: toSig})
		}
	}
	sort.Strings(ad.Added)
	sort.Strings(ad.Removed)
	sort.Slice(ad.Changed, func(i, j int) bool { return ad.Changed[i].Path < ad.Changed[j].Path })

	if len(ad.Added) > apiDiffCap {
		ad.AddedTruncated = len(ad.Added) - apiDiffCap
		ad.Added = ad.Added[:apiDiffCap]
	}
	if len(ad.Removed) > apiDiffCap {
		ad.RemovedTruncated = len(ad.Removed) - apiDiffCap
		ad.Removed = ad.Removed[:apiDiffCap]
	}
	if len(ad.Changed) > apiDiffCap {
		ad.ChangedTruncated = len(ad.Changed) - apiDiffCap
		ad.Changed = ad.Changed[:apiDiffCap]
	}
	return ad, ""
}

// flattenSymbols walks a DocsResponse tree and returns a dotted-path → signature
// map for all functions, classes, nested classes, methods, attributes, exceptions and
// constants across all modules. On dotted-path collisions across modules (rare in
// valid Python), last-write-wins. In a class, a method beats a nested class with the
// same name and a nested class beats an attribute. A function or class beats a
// constant with the same name in its module.
//
// An alias path counts as a path of its target, with the target's signature and
// members. Which module holds the definition is then not part of the comparison:
// moving a definition to a private module changes no path that stays importable.
// An alias whose target has no symbol, such as a module attribute, gets a row with
// the signature "-> target".
func flattenSymbols(d DocsResponse) map[string]string {
	out := make(map[string]string)
	// members maps a symbol's path to its member rows, keyed by the suffix after
	// that path.
	members := make(map[string]map[string]string)
	add := func(path, suffix, sig string) {
		out[path+suffix] = sig
		if members[path] == nil {
			members[path] = make(map[string]string)
		}
		members[path][suffix] = sig
	}
	// addClass adds a class and its members. A nested class counts as a member of the
	// top-level class, so an alias of that class gets the nested rows too.
	var addClass func(path, suffix string, cls DocSymbol)
	addClass = func(path, suffix string, cls DocSymbol) {
		add(path, suffix, withOverloads(cls))
		for _, a := range cls.Attributes {
			add(path, suffix+"."+a.Name, withDigest(attributeInputFrom(a).Signature(), a.DefaultDigest))
		}
		for _, n := range cls.Classes {
			addClass(path, suffix+"."+n.Name, n)
		}
		for _, m := range cls.Methods {
			add(path, suffix+"."+m.Name, withOverloads(m))
		}
	}
	for _, mod := range d.Modules {
		for _, c := range mod.Constants {
			add(mod.Name+"."+c.Name, "", withDigest(constantInputFrom(c).Signature(), c.DefaultDigest))
		}
		for _, fn := range mod.Functions {
			add(mod.Name+"."+fn.Name, "", withOverloads(fn))
		}
		for _, cls := range slices.Concat(mod.Classes, mod.Exceptions) {
			addClass(mod.Name+"."+cls.Name, "", cls)
		}
	}
	for _, mod := range d.Modules {
		for _, a := range mod.Aliases {
			path := mod.Name + "." + a.Name
			if _, defined := members[path]; defined {
				continue
			}
			target, ok := members[a.Target]
			if !ok {
				out[path] = aliasSignature(a.Target)
				continue
			}
			for suffix, sig := range target {
				out[path+suffix] = sig
			}
		}
	}
	return out
}

// withOverloads returns the signature a diff compares: the main signature joined
// with the overloads, so a change to an overload alone changes the row.
func withOverloads(sym DocSymbol) string {
	if len(sym.Overloads) == 0 {
		return sym.Signature
	}
	return sym.Signature + " [overloads: " + strings.Join(sym.Overloads, "; ") + "]"
}

// withDigest adds the digest of a cut value to a signature, so that a change past
// the cut changes the row.
func withDigest(sig, digest string) string {
	if digest == "" {
		return sig
	}
	return sig + " [default digest " + digest + "]"
}

// aliasSignature is the signature of an alias row, as symbols.txt prints it.
func aliasSignature(target string) string {
	return "-> " + target
}

// aliasTargets maps each alias path to its target. A definition beats an alias
// with the same path, as in flattenSymbols.
func aliasTargets(d DocsResponse) map[string]string {
	out := make(map[string]string)
	for _, mod := range d.Modules {
		if len(mod.Aliases) == 0 {
			continue
		}
		defined := make(map[string]bool)
		for _, sym := range slices.Concat(mod.Functions, mod.Classes, mod.Exceptions) {
			defined[sym.Name] = true
		}
		for _, c := range mod.Constants {
			defined[c.Name] = true
		}
		for _, a := range mod.Aliases {
			if !defined[a.Name] {
				out[mod.Name+"."+a.Name] = a.Target
			}
		}
	}
	return out
}

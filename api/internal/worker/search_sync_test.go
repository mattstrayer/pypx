package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
)

// topPackages are the 60 most downloaded packages in the top-pypi-packages
// 30-day dataset, which spells names the way PEP 503 normalizes them.
var topPackages = []struct {
	name      string
	downloads int64
}{
	{"boto3", 2441414355}, {"packaging", 1960895939}, {"typing-extensions", 1796281977}, {"certifi", 1718791262}, {"idna", 1693170010},
	{"urllib3", 1580136593}, {"charset-normalizer", 1527784869}, {"requests", 1475670244}, {"cryptography", 1361212430}, {"pyyaml", 1324717329},
	{"pluggy", 1322867461}, {"cffi", 1273720277}, {"python-dateutil", 1225542934}, {"pycparser", 1209975803}, {"pygments", 1205463114},
	{"pydantic", 1203961519}, {"pydantic-core", 1182786342}, {"numpy", 1152163457}, {"click", 1135332681}, {"setuptools", 1098034254},
	{"anyio", 1093549692}, {"typing-inspection", 1051475552}, {"annotated-types", 1044575753}, {"pytest", 1007568887}, {"h11", 1001503910},
	{"iniconfig", 981149321}, {"botocore", 973554306}, {"six", 969905103}, {"attrs", 928806237}, {"markupsafe", 844835786},
	{"httpx", 836336898}, {"httpcore", 823069265}, {"protobuf", 787934693}, {"python-dotenv", 768887110}, {"pyjwt", 752328611},
	{"s3transfer", 747685283}, {"opentelemetry-api", 735312907}, {"tzdata", 733952532}, {"starlette", 721341273}, {"pandas", 714859920},
	{"pillow", 714619152}, {"jinja2", 702414073}, {"uvicorn", 698214538}, {"rpds-py", 689485580}, {"jsonschema", 678388946},
	{"platformdirs", 670447798}, {"referencing", 649095064}, {"jsonschema-specifications", 645716738}, {"pathspec", 634532780}, {"filelock", 628533301},
	{"jmespath", 623778879}, {"markdown-it-py", 613819926}, {"pip", 607360230}, {"tomlkit", 603687589}, {"rich", 588377806},
	{"fsspec", 584531966}, {"mdurl", 578333381}, {"annotated-doc", 575954238}, {"multidict", 574869389}, {"aiobotocore", 564155414},
}

// registered maps the dataset's normalized names to the spelling PyPI's simple
// index lists for the few that differ.
var registered = map[string]string{
	"pydantic-core": "pydantic_core",
	"pyyaml":        "PyYAML",
	"pygments":      "Pygments",
	"markupsafe":    "MarkupSafe",
	"jinja2":        "Jinja2",
	"pillow":        "Pillow",
	"pyjwt":         "PyJWT",
}

func registeredName(normalized string) string {
	if r, ok := registered[normalized]; ok {
		return r
	}
	return normalized
}

func simpleBody(names ...string) string {
	var b strings.Builder
	b.WriteString(`{"meta":{"api-version":"1.4"},"projects":[`)
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"name":%q}`, n)
	}
	b.WriteString(`]}`)
	return b.String()
}

// listingMux serves whatever names the test sets as the simple index.
type listingMux struct {
	mu    sync.Mutex
	names []string
	body  string
}

func (l *listingMux) set(names ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.names, l.body = names, ""
}

func (l *listingMux) setBody(body string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.body = body
}

func (l *listingMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
	if l.body != "" {
		_, _ = w.Write([]byte(l.body))
		return
	}
	_, _ = w.Write([]byte(simpleBody(l.names...)))
}

func newSyncWorker(t *testing.T, simple http.Handler, top http.Handler, pypiHandler http.Handler, cfg Config) (*Worker, *search.Index) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/simple/", simple)
	if top != nil {
		mux.Handle("/top-packages.json", top)
	}
	if pypiHandler != nil {
		mux.Handle("/pypi/", pypiHandler)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatalf("create search index: %v", err)
	}
	t.Cleanup(func() { idx.Close() })
	return newWorkerOn(t, srv.URL, idx, cfg), idx
}

func newWorkerOn(t *testing.T, base string, idx *search.Index, cfg Config) *Worker {
	t.Helper()
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatalf("create cache: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	cfg.SimpleAPIURL = base + "/simple/"
	cfg.TopPackagesURL = base + "/top-packages.json"
	cfg.IndexSyncEvery = time.Hour
	if cfg.SummaryRate == 0 {
		cfg.SummaryRate = 10_000
	}
	return New(pypi.NewClient(pypi.WithBaseURL(base)), c, idx, cfg)
}

func topHandler() http.Handler {
	rows := make([]map[string]any, len(topPackages))
	for i, p := range topPackages {
		rows[i] = map[string]any{"project": p.name, "download_count": p.downloads}
	}
	body, _ := json.Marshal(map[string]any{"rows": rows})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
}

func allRegisteredNames() []string {
	names := make([]string, len(topPackages))
	for i, p := range topPackages {
		names[i] = registeredName(p.name)
	}
	return names
}

// pypiFake serves /pypi/{name}/json with a summary and keywords derived from
// the registered name, counting requests. The client asks for the PEP 503
// normalized name, as pypi.org takes it, and the answer carries the spelling the
// project registered. failAfter, when positive, answers 503 to every request
// past that many.
type pypiFake struct {
	total     atomic.Int32
	failAfter int32
}

func (p *pypiFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/pypi/"), "/json")
	for _, registered := range allRegisteredNames() {
		if pypi.NormalizeName(registered) == name {
			name = registered
		}
	}
	n := p.total.Add(1)
	if p.failAfter > 0 && n > p.failAfter {
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"info":{"name":%q,"version":"1.0","summary":"Summary of %s","keywords":"kw-%s"},"releases":{},"urls":[]}`, name, name, name)
}

// TestSyncDownloads_MatchesNamesPyPIRegistersWithSeparators covers the
// downloads-sync claim: the dataset's pydantic-core and ruamel-yaml reach the
// packages PyPI registers as pydantic_core and ruamel.yaml.
func TestSyncDownloads_MatchesNamesPyPIRegistersWithSeparators(t *testing.T) {
	simple := &listingMux{}
	simple.set("pydantic", "pydantic_core", "ruamel.yaml", "zope.interface", "prompt_toolkit", "PyYAML")
	top := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rows":[{"project":"pydantic","download_count":1203961519},{"project":"pydantic-core","download_count":1182786342},{"project":"ruamel-yaml","download_count":179636282},{"project":"zope-interface","download_count":51533281},{"project":"prompt-toolkit","download_count":222445006},{"project":"pyyaml","download_count":1324717329}]}`))
	})
	w, idx := newSyncWorker(t, simple, top, nil, Config{})
	ctx := context.Background()
	if err := w.SyncIndex(ctx); err != nil {
		t.Fatalf("SyncIndex: %v", err)
	}
	if err := w.SyncDownloads(ctx); err != nil {
		t.Fatalf("SyncDownloads: %v", err)
	}

	want := map[string]int64{
		"pydantic_core":  1182786342,
		"ruamel.yaml":    179636282,
		"zope.interface": 51533281,
		"prompt_toolkit": 222445006,
		"PyYAML":         1324717329,
	}
	for name, downloads := range want {
		e, ok, err := idx.Lookup(context.Background(), name)
		if err != nil || !ok {
			t.Fatalf("Lookup(%q): ok=%v err=%v", name, ok, err)
		}
		if e.Downloads != downloads {
			t.Errorf("%s downloads = %d, want %d", name, e.Downloads, downloads)
		}
	}
}

// TestSyncIndex_RemovesNamesThatLeftPyPI reproduces the audit's finding that
// "reqeust", gone from PyPI, stayed searchable: after a second listing without
// it, it no longer is.
func TestSyncIndex_RemovesNamesThatLeftPyPI(t *testing.T) {
	names := allRegisteredNames()[:40]
	names = append(names, "reqeust")
	simple := &listingMux{}
	simple.set(names...)
	w, idx := newSyncWorker(t, simple, nil, nil, Config{})
	ctx := context.Background()
	if err := w.SyncIndex(ctx); err != nil {
		t.Fatalf("first SyncIndex: %v", err)
	}
	if got, _ := idx.Search(ctx, "reqeust", 5); len(got) != 1 || got[0].Name != "reqeust" {
		t.Fatalf("before the second sync Search(reqeust) = %+v, want reqeust", got)
	}

	simple.set(names[:40]...)
	if err := w.SyncIndex(ctx); err != nil {
		t.Fatalf("second SyncIndex: %v", err)
	}
	if got, _ := idx.Search(ctx, "reqeust", 5); len(got) != 0 {
		t.Errorf("Search(reqeust) = %+v after it left the listing, want nothing", got)
	}
	if n, _ := idx.Count(); n != 40 {
		t.Errorf("Count = %d, want 40", n)
	}
}

// TestSyncIndex_KeepsNamesWhenListingIsPartial covers the partial-listing
// guard: a truncated body, and a well-formed listing holding a fraction of the
// index, delete nothing.
func TestSyncIndex_KeepsNamesWhenListingIsPartial(t *testing.T) {
	names := allRegisteredNames()[:40]
	simple := &listingMux{}
	simple.set(names...)
	w, idx := newSyncWorker(t, simple, nil, nil, Config{})
	ctx := context.Background()
	if err := w.SyncIndex(ctx); err != nil {
		t.Fatalf("first SyncIndex: %v", err)
	}

	body := simpleBody(names[:10]...)
	simple.setBody(body[:len(body)-40])
	if err := w.SyncIndex(ctx); err == nil {
		t.Error("SyncIndex on a truncated body returned no error")
	}
	if n, _ := idx.Count(); n != 40 {
		t.Errorf("Count = %d after a truncated listing, want 40", n)
	}

	simple.set(names[:10]...)
	if err := w.SyncIndex(ctx); err != nil {
		t.Fatalf("SyncIndex on a short listing: %v", err)
	}
	if n, _ := idx.Count(); n != 40 {
		t.Errorf("Count = %d after a listing of 10 of 40 names, want 40", n)
	}

	simple.setBody(`{"projects":null}`)
	if err := w.SyncIndex(ctx); err != nil {
		t.Fatalf("SyncIndex on an empty listing: %v", err)
	}
	if n, _ := idx.Count(); n != 40 {
		t.Errorf("Count = %d after an empty listing, want 40", n)
	}
}

// TestSyncTopSummaries_BackfillsEveryTopPackage covers the blank-summary claim:
// with the default configuration, all 60 top packages, not only the first 50,
// get a summary and keywords that a description query then finds, and a second
// run asks PyPI for nothing.
func TestSyncTopSummaries_BackfillsEveryTopPackage(t *testing.T) {
	simple := &listingMux{}
	simple.set(allRegisteredNames()...)
	fake := &pypiFake{}
	w, idx := newSyncWorker(t, simple, topHandler(), fake, Config{})
	ctx := context.Background()

	w.runRound(ctx, "test")
	for _, p := range topPackages {
		name := registeredName(p.name)
		e, ok, _ := idx.Lookup(context.Background(), name)
		if want := "Summary of " + name; !ok || e.Summary != want {
			t.Errorf("%s summary = %q (found %v), want %q", name, e.Summary, ok, want)
		}
	}
	// aiobotocore is the 60th package, beyond the 50 the worker used to read.
	if got, _ := idx.Search(ctx, "kw-aiobotocore", 5); len(got) != 1 || got[0].Name != "aiobotocore" {
		t.Errorf("Search(kw-aiobotocore) = %+v, want aiobotocore found by its keyword", got)
	}
	if n := fake.total.Load(); n != 60 {
		t.Errorf("PyPI saw %d requests, want 60", n)
	}

	w.runRound(ctx, "test")
	if n := fake.total.Load(); n != 60 {
		t.Errorf("a second run made %d requests in total, want 60 (nothing had aged)", n)
	}
}

// captureLog returns what the worker logs until the test ends. Failed attempts
// are visible only there: the PyPI client's circuit breaker answers the attempts
// after the fifth failure without sending a request, so a request count cannot
// tell a backfill that stopped from one that kept trying.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

// TestSyncTopSummaries_StopsWhenPyPIFailsAndResumes covers politeness toward a
// failing PyPI: the backfill stops after a few failures in a row instead of
// working through all 60 packages, and a later run reads only what the first
// did not.
func TestSyncTopSummaries_StopsWhenPyPIFailsAndResumes(t *testing.T) {
	simple := &listingMux{}
	simple.set(allRegisteredNames()...)
	failing := &pypiFake{failAfter: 30}
	w, idx := newSyncWorker(t, simple, topHandler(), failing, Config{})
	ctx := context.Background()
	if err := w.SyncIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.SyncDownloads(ctx); err != nil {
		t.Fatal(err)
	}

	logged := captureLog(t)
	if err := w.SyncTopSummaries(ctx, 15000); err == nil {
		t.Fatal("SyncTopSummaries returned nil with PyPI failing, want an error so the round retries it")
	}
	// Past the limit, only the requests already in flight may still fail, and
	// each success among them can restart the count of failures in a row. A
	// backfill that ignored failures would log all 30 unread packages.
	failed := strings.Count(logged.String(), "worker: summary fetch")
	if limit := summaryMaxFailures + (summaryConcurrency-1)*(summaryMaxFailures-1); failed > limit {
		t.Errorf("%d fetches failed before the run stopped, want at most %d; 30 packages were still unread", failed, limit)
	}
	read := 0
	for _, p := range topPackages {
		if e, _, _ := idx.Lookup(context.Background(), p.name); e.Summary != "" {
			read++
		}
	}
	// PyPI answered 30 requests; those still in flight when the run stopped are
	// cut off with it, and the next run reads them again.
	if read > 30 || read < 30-summaryConcurrency {
		t.Fatalf("%d packages have a summary after the interrupted run, want between %d and 30", read, 30-summaryConcurrency)
	}

	healthy := &pypiFake{}
	mux := http.NewServeMux()
	mux.Handle("/pypi/", healthy)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	w2 := newWorkerOn(t, srv.URL, idx, Config{})
	if err := w2.SyncTopSummaries(ctx, 15000); err != nil {
		t.Fatalf("resumed SyncTopSummaries: %v", err)
	}
	if n, want := int(healthy.total.Load()), len(topPackages)-read; n != want {
		t.Errorf("the resumed run made %d requests, want only the %d packages still unread", n, want)
	}
	for _, p := range topPackages {
		if e, _, _ := idx.Lookup(context.Background(), p.name); e.Summary == "" {
			t.Errorf("%s has no summary after the resumed run", p.name)
		}
	}
}

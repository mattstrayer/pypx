package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func names(entries []PackageEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}

func mustSearch(t *testing.T, idx *Index, query string, limit int) []PackageEntry {
	t.Helper()
	got, err := idx.Search(context.Background(), query, limit)
	if err != nil {
		t.Fatalf("Search(%q, %d): %v", query, limit, err)
	}
	return got
}

// planOf returns the EXPLAIN QUERY PLAN detail lines of a statement.
func planOf(t *testing.T, idx *Index, query string, args ...any) string {
	t.Helper()
	rows, err := idx.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	return strings.Join(lines, "\n")
}

// TestNormalizeName pins PEP 503 normalization with names the downloads dataset
// and PyPI's simple index spell differently (intent: P5 downloads-sync claim).
func TestNormalizeName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"pydantic_core", "pydantic-core"},
		{"ruamel.yaml", "ruamel-yaml"},
		{"zope.interface", "zope-interface"},
		{"PyYAML", "pyyaml"},
		{"typing_extensions", "typing-extensions"},
		{"Foo__Bar..baz--qux", "foo-bar-baz-qux"},
		{"requests", "requests"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeName(tc.in); got != tc.want {
			t.Errorf("NormalizeName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestSearch_PopularOrderedByDownloadsThenFill covers the two-phase ranking:
// packages with downloads come first ordered by downloads, and packages
// without downloads only fill the room that is left.
func TestSearch_PopularOrderedByDownloadsThenFill(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "pydantic-yaml"},
		{Name: "pydantic-xml"},
		{Name: "pydantic-settings", Downloads: 514_223_013},
		{Name: "pydantic", Downloads: 1_203_961_519},
		{Name: "pydantic_core", Downloads: 1_182_786_342},
		{Name: "pydantic-extra-types", Downloads: 61_614_110},
		{Name: "pydantic-factories"},
		{Name: "openapi-pydantic", Downloads: 80_589_517},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	wantPopular := []string{"pydantic", "pydantic_core", "pydantic-settings", "openapi-pydantic", "pydantic-extra-types"}

	if got := names(mustSearch(t, idx, "pyd", 5)); !slices.Equal(got, wantPopular) {
		t.Errorf("Search(pyd, 5) = %v, want %v", got, wantPopular)
	}
	if got := names(mustSearch(t, idx, "pyd", 3)); !slices.Equal(got, wantPopular[:3]) {
		t.Errorf("Search(pyd, 3) = %v, want %v", got, wantPopular[:3])
	}

	got := names(mustSearch(t, idx, "pyd", 7))
	if len(got) != 7 || !slices.Equal(got[:5], wantPopular) {
		t.Fatalf("Search(pyd, 7) = %v, want the five popular packages first", got)
	}
	fill := got[5:]
	for _, n := range fill {
		if !slices.Contains([]string{"pydantic-yaml", "pydantic-xml", "pydantic-factories"}, n) {
			t.Errorf("fill row %q is not one of the zero-download packages", n)
		}
	}
	if fill[0] == fill[1] {
		t.Errorf("fill rows repeat %q", fill[0])
	}

	if got := mustSearch(t, idx, "pyd", 100); len(got) != 8 {
		t.Errorf("Search(pyd, 100) returned %d rows (%v), want all 8", len(got), names(got))
	}
}

// TestSearch_ExactNameFirstAndNeverRepeated checks the exact-name hit leads
// whatever its downloads and appears once at every limit, whether it is in
// the popular set or not.
func TestSearch_ExactNameFirstAndNeverRepeated(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "flask", Downloads: 10},
		{Name: "flask-cors", Downloads: 5_000_000},
		{Name: "flask-login", Downloads: 3_000_000},
		{Name: "flask-babel"},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	want := []string{"flask", "flask-cors", "flask-login", "flask-babel"}
	for limit := 1; limit <= 6; limit++ {
		got := names(mustSearch(t, idx, "flask", limit))
		if wantN := min(limit, len(want)); !slices.Equal(got, want[:wantN]) {
			t.Errorf("Search(flask, %d) = %v, want %v", limit, got, want[:wantN])
		}
	}

	// An exact hit without downloads still leads the popular matches.
	if err := idx.UpsertBatch([]PackageEntry{{Name: "py"}, {Name: "PyYAML", Downloads: 1_324_717_329}}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if got := names(mustSearch(t, idx, "py", 2)); !slices.Equal(got, []string{"py", "PyYAML"}) {
		t.Errorf("Search(py, 2) = %v, want [py PyYAML]", got)
	}
}

// TestSearch_ExactHitIgnoresSeparatorAndCase covers the exact-name check
// following PEP 503: the typed query typing_extensions or "scikit learn" leads
// with the registered typing-extensions or scikit-learn even when a longer name
// has more downloads.
func TestSearch_ExactHitIgnoresSeparatorAndCase(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "typing-extensions-qpython", Downloads: 1000},
		{Name: "typing-extensions", Downloads: 10},
		{Name: "scikit-learn-intelex", Downloads: 136_542},
		{Name: "scikit-learn", Downloads: 10},
		{Name: "Django", Downloads: 52_103_766},
		{Name: "django-cors-headers", Downloads: 90_000_000},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	for query, want := range map[string]string{
		"typing_extensions": "typing-extensions",
		"Typing.Extensions": "typing-extensions",
		"scikit learn":      "scikit-learn",
		"DJANGO":            "Django",
	} {
		got := mustSearch(t, idx, query, 3)
		if len(got) == 0 || got[0].Name != want {
			t.Errorf("Search(%q) = %v, want %q first", query, names(got), want)
		}
	}
}

// TestSearch_StopsWhenContextIsDone covers the uncancellable-query claim: a
// query whose request is gone returns the context's error instead of running.
func TestSearch_StopsWhenContextIsDone(t *testing.T) {
	idx := mustNewIndex(t)
	mustUpsert(t, idx, PackageEntry{Name: "requests", Downloads: 1_475_670_244})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := idx.Search(ctx, "requests", 5); !errors.Is(err, context.Canceled) {
		t.Errorf("Search with a cancelled context: err = %v, want context.Canceled", err)
	}

	// The exact-name lookup fails first above, so the ranking queries, which are
	// the ones that run for hundreds of milliseconds, are checked on their own.
	for name, query := range map[string]string{"popular": popularSQL, "fill": fillSQL} {
		err := idx.collect(ctx, query, `"req"*`, 5, func(int64, PackageEntry) {})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s query with a cancelled context: err = %v, want context.Canceled", name, err)
		}
	}
}

// TestSearch_CapsHowManyRowsItReturns covers the code-scanning finding that
// Search sized its result slice from a caller's limit: a limit past the cap
// returns the cap, not every match.
func TestSearch_CapsHowManyRowsItReturns(t *testing.T) {
	idx := mustNewIndex(t)
	entries := make([]PackageEntry, 150)
	for i := range entries {
		entries[i] = PackageEntry{Name: fmt.Sprintf("pyfoo-%03d", i), Downloads: int64(1000 - i)}
	}
	if err := idx.UpsertBatch(entries); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	got, err := idx.Search(context.Background(), "pyfoo", 1_000_000)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != maxSearchResults {
		t.Errorf("Search with limit 1000000 returned %d rows, want %d", len(got), maxSearchResults)
	}
}

// TestSearchQueriesAvoidSortingEveryMatch covers the 24-CPU-seconds claim at
// the plan level: the query that reads the full index has no ORDER BY, so it
// stops at LIMIT, while the one that sorts is limited to packages with
// downloads.
func TestSearchQueriesAvoidSortingEveryMatch(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "pandas", Downloads: 400_000_000},
		{Name: "pytest", Downloads: 1_007_568_887},
		{Name: "pyfoo"},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	if fill := planOf(t, idx, fillSQL, `"p"*`, 5); strings.Contains(fill, "TEMP B-TREE") {
		t.Errorf("fill query sorts its matches:\n%s", fill)
	}

	rowsOf := func(query string) []string {
		rows, err := idx.db.Query(query, `"p"*`, 10)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, downloads int64
			var name, summary string
			if err := rows.Scan(&id, &name, &summary, &downloads); err != nil {
				t.Fatal(err)
			}
			out = append(out, name)
		}
		return out
	}
	if got := rowsOf(popularSQL); !slices.Equal(got, []string{"pytest", "pandas"}) {
		t.Errorf("popular query returned %v, want only the packages with downloads, most first", got)
	}
	if got := rowsOf(fillSQL); len(got) != 3 {
		t.Errorf("fill query returned %v, want all three packages", got)
	}
}

// TestFTSHasPrefixIndexes checks the full table keeps prefix indexes for one to
// three characters, which is what lets "p"* read its first rows off the index
// (measured at 0.3 ms against 84 ms without on the real 980K-name index).
func TestFTSHasPrefixIndexes(t *testing.T) {
	idx := mustNewIndex(t)
	var def string
	if err := idx.db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'packages_fts'`).Scan(&def); err != nil {
		t.Fatalf("read packages_fts definition: %v", err)
	}
	if !strings.Contains(def, "prefix='1 2 3'") {
		t.Errorf("packages_fts definition lacks prefix='1 2 3': %s", def)
	}
}

// TestUpdateDownloadsBatch_MatchesRegisteredNames covers the downloads-sync
// claim: the dataset lists pydantic-core, prompt-toolkit, ruamel-yaml and
// zope-interface while PyPI registers pydantic_core, prompt_toolkit, ruamel.yaml
// and zope.interface, and all four must receive downloads.
func TestUpdateDownloadsBatch_MatchesRegisteredNames(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "pydantic"},
		{Name: "pydantic_core"},
		{Name: "prompt_toolkit"},
		{Name: "ruamel.yaml"},
		{Name: "zope.interface"},
		{Name: "PyYAML"},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	matched, err := idx.UpdateDownloadsBatch([]PackageEntry{
		{Name: "pydantic", Downloads: 1_203_961_519},
		{Name: "pydantic-core", Downloads: 1_182_786_342},
		{Name: "prompt-toolkit", Downloads: 222_445_006},
		{Name: "ruamel-yaml", Downloads: 179_636_282},
		{Name: "zope-interface", Downloads: 51_533_281},
		{Name: "pyyaml", Downloads: 1_324_717_329},
		{Name: "left-pad-for-python", Downloads: 7},
	})
	if err != nil {
		t.Fatalf("UpdateDownloadsBatch: %v", err)
	}
	if matched != 6 {
		t.Errorf("matched = %d, want 6 (the unknown package is not counted)", matched)
	}

	want := map[string]int64{
		"pydantic_core":  1_182_786_342,
		"prompt_toolkit": 222_445_006,
		"ruamel.yaml":    179_636_282,
		"zope.interface": 51_533_281,
		"PyYAML":         1_324_717_329,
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

	// pydantic_core now ranks in the popular phase, second behind pydantic.
	if got := names(mustSearch(t, idx, "pydantic", 5)); !slices.Equal(got, []string{"pydantic", "pydantic_core"}) {
		t.Errorf("Search(pydantic) = %v, want [pydantic pydantic_core]", got)
	}
}

// TestUpdateDownloadsBatch_KeepsPopularTableInStep covers a package gaining
// downloads (joins the popular table) and losing them (leaves it).
func TestUpdateDownloadsBatch_KeepsPopularTableInStep(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{{Name: "httpx"}, {Name: "httpcore", Downloads: 40_000_000}}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if _, err := idx.UpdateDownloadsBatch([]PackageEntry{{Name: "httpx", Downloads: 50_000_000}, {Name: "httpcore", Downloads: 0}}); err != nil {
		t.Fatalf("UpdateDownloadsBatch: %v", err)
	}

	var inPopular []string
	rows, err := idx.db.Query(`SELECT m.name FROM popular_fts p JOIN packages_meta m ON m.id = p.rowid ORDER BY m.name`)
	if err != nil {
		t.Fatalf("read popular_fts: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		inPopular = append(inPopular, n)
	}
	if !slices.Equal(inPopular, []string{"httpx"}) {
		t.Errorf("popular_fts holds %v, want [httpx]", inPopular)
	}
}

// TestDownloadsMatchUsesNameIndex covers the full-scan claim: matching a
// dataset name, and Lookup, are index searches on name_norm, not scans.
func TestDownloadsMatchUsesNameIndex(t *testing.T) {
	idx := mustNewIndex(t)
	mustUpsert(t, idx, PackageEntry{Name: "pydantic_core"})

	for name, q := range map[string]string{"findMeta": findMetaSQL, "Lookup": lookupSQL} {
		plan := planOf(t, idx, q, "pydantic-core")
		if !strings.Contains(plan, "idx_meta_name_norm") || strings.Contains(plan, "SCAN") {
			t.Errorf("%s is not an index search on name_norm:\n%s", name, plan)
		}
	}
}

// TestNameNormIsUnique covers the guard that keeps two spellings of one project
// from both entering the index.
func TestNameNormIsUnique(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{{Name: "Flask"}, {Name: "flask"}, {Name: "ruamel.yaml"}, {Name: "ruamel_yaml"}}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if n, _ := idx.Count(); n != 2 {
		t.Errorf("Count = %d, want 2 (one row per normalized name)", n)
	}
	var ftsRows int
	if err := idx.db.QueryRow(`SELECT count(*) FROM packages_fts`).Scan(&ftsRows); err != nil || ftsRows != 2 {
		t.Errorf("packages_fts rows = %d (err %v), want 2", ftsRows, err)
	}
}

// TestDescriptionSearchFindsBackfilledPackages covers the blank-summary claim:
// once a package's summary and keywords are recorded, a query that appears
// only there finds it, popular or not.
func TestDescriptionSearchFindsBackfilledPackages(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "polars", Downloads: 120_000_000},
		{Name: "dataframely"},
		{Name: "gspread-dataframe", Downloads: 2_984_703},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if got := names(mustSearch(t, idx, "blazingly", 5)); len(got) != 0 {
		t.Fatalf("before the backfill Search(blazingly) = %v, want nothing", got)
	}

	if err := idx.UpdateDetailsBatch([]PackageDetails{
		{Name: "polars", Summary: "Blazingly fast DataFrame library", Keywords: "dataframe, arrow, out-of-core"},
		{Name: "dataframely", Summary: "A declarative, polars-native data frame validation library", Keywords: ""},
	}, time.Unix(1_700_000_000, 0)); err != nil {
		t.Fatalf("UpdateDetailsBatch: %v", err)
	}

	got := mustSearch(t, idx, "blazingly", 5)
	if len(got) != 1 || got[0].Name != "polars" || got[0].Summary != "Blazingly fast DataFrame library" {
		t.Errorf("Search(blazingly) = %+v, want polars with its summary", got)
	}
	if got := names(mustSearch(t, idx, "out-of-core", 5)); !slices.Equal(got, []string{"polars"}) {
		t.Errorf("Search(out-of-core) = %v, want the keyword to find polars", got)
	}
	// dataframely has no downloads, so only the fill phase can find it.
	if got := names(mustSearch(t, idx, "declarative", 5)); !slices.Equal(got, []string{"dataframely"}) {
		t.Errorf("Search(declarative) = %v, want [dataframely]", got)
	}
	if got := names(mustSearch(t, idx, "dataframe", 5)); !slices.Equal(got, []string{"polars", "gspread-dataframe", "dataframely"}) {
		t.Errorf("Search(dataframe) = %v, want [polars gspread-dataframe dataframely]", got)
	}
}

// TestUpsertDetails covers recording what a package page read from PyPI.
func TestUpsertDetails(t *testing.T) {
	idx := mustNewIndex(t)
	t0 := time.Unix(1_700_000_000, 0)

	// A package the index has not seen is added and findable by description.
	if err := idx.UpsertDetails(PackageDetails{Name: "marimo", Summary: "A next-generation Python notebook", Keywords: "notebook, reactive"}, t0); err != nil {
		t.Fatalf("UpsertDetails new: %v", err)
	}
	if got := names(mustSearch(t, idx, "notebook", 5)); !slices.Equal(got, []string{"marimo"}) {
		t.Fatalf("Search(notebook) = %v, want [marimo]", got)
	}

	detailsAt := func() int64 {
		var at int64
		if err := idx.db.QueryRow(`SELECT details_at FROM packages_meta WHERE name = 'marimo'`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	if at := detailsAt(); at != t0.Unix() {
		t.Errorf("details_at = %d, want %d", at, t0.Unix())
	}

	// The same text an hour later writes nothing.
	if err := idx.UpsertDetails(PackageDetails{Name: "marimo", Summary: "A next-generation Python notebook", Keywords: "notebook, reactive"}, t0.Add(time.Hour)); err != nil {
		t.Fatalf("UpsertDetails unchanged: %v", err)
	}
	if at := detailsAt(); at != t0.Unix() {
		t.Errorf("unchanged text rewrote the row: details_at = %d, want %d", at, t0.Unix())
	}

	// A day later the stamp is refreshed.
	if err := idx.UpsertDetails(PackageDetails{Name: "marimo", Summary: "A next-generation Python notebook", Keywords: "notebook, reactive"}, t0.Add(25*time.Hour)); err != nil {
		t.Fatalf("UpsertDetails old stamp: %v", err)
	}
	if at := detailsAt(); at != t0.Add(25*time.Hour).Unix() {
		t.Errorf("details_at = %d, want it refreshed to %d", at, t0.Add(25*time.Hour).Unix())
	}

	// New text replaces the old: the old words stop matching.
	if err := idx.UpsertDetails(PackageDetails{Name: "marimo", Summary: "Reactive notebooks stored as pure Python", Keywords: ""}, t0.Add(26*time.Hour)); err != nil {
		t.Fatalf("UpsertDetails changed: %v", err)
	}
	if got := names(mustSearch(t, idx, "next-generation", 5)); len(got) != 0 {
		t.Errorf("Search(next-generation) = %v after the summary changed, want nothing", got)
	}
	if got := names(mustSearch(t, idx, "stored", 5)); !slices.Equal(got, []string{"marimo"}) {
		t.Errorf("Search(stored) = %v, want [marimo]", got)
	}
}

// TestUpsertDetails_UpdatesPopularPackage checks a package with downloads is
// found by its new text through the popular table, and that the registered
// spelling is not replaced by the one the visitor typed.
func TestUpsertDetails_UpdatesPopularPackage(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{{Name: "PyYAML", Downloads: 1_324_717_329}}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if err := idx.UpsertDetails(PackageDetails{Name: "pyyaml", Summary: "YAML parser and emitter for Python"}, time.Unix(1_700_000_000, 0)); err != nil {
		t.Fatalf("UpsertDetails: %v", err)
	}
	got := mustSearch(t, idx, "emitter", 5)
	if len(got) != 1 || got[0].Name != "PyYAML" || got[0].Downloads != 1_324_717_329 {
		t.Errorf("Search(emitter) = %+v, want the existing PyYAML row with its downloads", got)
	}
	if n, _ := idx.Count(); n != 1 {
		t.Errorf("Count = %d, want 1", n)
	}
}

// TestUpsertDetails_BoundsStoredText covers a hostile summary and keyword list
// not bloating the index.
func TestUpsertDetails_BoundsStoredText(t *testing.T) {
	idx := mustNewIndex(t)
	long := strings.Repeat("é", 2000)
	if err := idx.UpsertDetails(PackageDetails{Name: "bloat", Summary: long, Keywords: long}, time.Unix(1_700_000_000, 0)); err != nil {
		t.Fatalf("UpsertDetails: %v", err)
	}
	var summary, keywords string
	if err := idx.db.QueryRow(`SELECT summary, keywords FROM packages_meta WHERE name = 'bloat'`).Scan(&summary, &keywords); err != nil {
		t.Fatal(err)
	}
	if len(summary) > maxSummaryLen || len(keywords) > maxKeywordsLen {
		t.Errorf("stored %d summary bytes and %d keyword bytes, want at most %d and %d", len(summary), len(keywords), maxSummaryLen, maxKeywordsLen)
	}
	if !strings.HasPrefix(long, summary) {
		t.Errorf("truncation split a character: %q", summary[len(summary)-4:])
	}
}

// TestStaleDetails covers choosing what the backfill reads: the top packages
// by downloads whose text was never read or was read before the cutoff.
func TestStaleDetails(t *testing.T) {
	idx := mustNewIndex(t)
	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "boto3", Downloads: 2_441_414_355},
		{Name: "packaging", Downloads: 1_960_895_939},
		{Name: "typing-extensions", Downloads: 1_796_281_977},
		{Name: "requests", Downloads: 1_475_670_244},
		{Name: "obscure-pkg"},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	read := time.Unix(1_700_000_000, 0)
	if err := idx.UpdateDetailsBatch([]PackageDetails{{Name: "packaging", Summary: "Core utilities for Python packages"}}, read); err != nil {
		t.Fatalf("UpdateDetailsBatch: %v", err)
	}

	got, err := idx.StaleDetails(3, read.Add(-time.Hour))
	if err != nil {
		t.Fatalf("StaleDetails: %v", err)
	}
	// Top 3 by downloads are boto3, packaging, typing-extensions; packaging was read after the cutoff.
	if want := []string{"boto3", "typing-extensions"}; !slices.Equal(got, want) {
		t.Errorf("StaleDetails(3) = %v, want %v", got, want)
	}

	got, err = idx.StaleDetails(10, read.Add(time.Hour))
	if err != nil {
		t.Fatalf("StaleDetails: %v", err)
	}
	if want := []string{"boto3", "packaging", "typing-extensions", "requests"}; !slices.Equal(got, want) {
		t.Errorf("StaleDetails after the cutoff passed = %v, want %v (packages without downloads are never listed)", got, want)
	}
}

// prunePackages are 40 registered PyPI names, spelled as the simple index lists
// them.
var prunePackages = []string{
	"requests", "urllib3", "certifi", "idna", "charset-normalizer",
	"numpy", "pandas", "python-dateutil", "pytz", "six",
	"setuptools", "wheel", "pip", "packaging", "typing_extensions",
	"pydantic", "pydantic_core", "annotated-types", "PyYAML", "click",
	"Flask", "Jinja2", "MarkupSafe", "Werkzeug", "itsdangerous",
	"Django", "sqlparse", "asgiref", "boto3", "botocore",
	"s3transfer", "jmespath", "attrs", "pytest", "pluggy",
	"iniconfig", "rich", "Pygments", "markdown-it-py", "mdurl",
}

func pruneFixture(t *testing.T) *Index {
	t.Helper()
	idx := mustNewIndex(t)
	entries := make([]PackageEntry, len(prunePackages))
	for i, n := range prunePackages {
		entries[i] = PackageEntry{Name: n, Summary: "summary of " + n}
	}
	if err := idx.UpsertBatch(entries); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if _, err := idx.UpdateDownloadsBatch([]PackageEntry{{Name: "pygments", Downloads: 1_205_463_114}, {Name: "requests", Downloads: 1_475_670_244}}); err != nil {
		t.Fatalf("UpdateDownloadsBatch: %v", err)
	}
	return idx
}

func listingOf(names ...string) *NameSet {
	var s NameSet
	for _, n := range names {
		s.Add(n)
	}
	return &s
}

// tableCounts returns the row counts of packages_meta, packages_fts and
// popular_fts.
func tableCounts(t *testing.T, idx *Index) (meta, fts, popular int) {
	t.Helper()
	for q, dst := range map[string]*int{
		`SELECT count(*) FROM packages_meta`: &meta,
		`SELECT count(*) FROM packages_fts`:  &fts,
		`SELECT count(*) FROM popular_fts`:   &popular,
	} {
		if err := idx.db.QueryRow(q).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return
}

// TestPruneAbsent_RemovesNamesThatLeftTheListing covers deleting names that
// left PyPI's simple index, across all three tables, while keeping names the
// listing spells differently (pydantic-core for the registered pydantic_core).
func TestPruneAbsent_RemovesNamesThatLeftTheListing(t *testing.T) {
	idx := pruneFixture(t)

	var present []string
	for _, n := range prunePackages {
		switch n {
		case "mdurl", "Pygments":
			continue
		case "pydantic_core":
			n = "pydantic-core"
		}
		present = append(present, n)
	}

	pruned, err := idx.PruneAbsent(context.Background(), listingOf(present...))
	if err != nil {
		t.Fatalf("PruneAbsent: %v", err)
	}
	if pruned != 2 {
		t.Errorf("pruned = %d, want 2", pruned)
	}
	for _, gone := range []string{"mdurl", "Pygments"} {
		if _, ok, _ := idx.Lookup(context.Background(), gone); ok {
			t.Errorf("%s is still in the index", gone)
		}
		if got := names(mustSearch(t, idx, gone, 5)); len(got) != 0 {
			t.Errorf("Search(%s) = %v after pruning, want nothing", gone, got)
		}
	}
	if _, ok, _ := idx.Lookup(context.Background(), "pydantic_core"); !ok {
		t.Error("pydantic_core was pruned although the listing names it as pydantic-core")
	}
	meta, fts, popular := tableCounts(t, idx)
	if meta != 38 || fts != 38 || popular != 1 {
		t.Errorf("rows meta=%d fts=%d popular=%d, want 38, 38 and 1 (only requests still has downloads)", meta, fts, popular)
	}
}

// TestPruneAbsent_RefusesUntrustworthyListings covers the partial-listing
// guard: a listing that is far smaller than the index, empty, or that would
// remove a tenth of it deletes nothing.
func TestPruneAbsent_RefusesUntrustworthyListings(t *testing.T) {
	idx := pruneFixture(t)

	cases := []struct {
		name    string
		listing *NameSet
		want    error
	}{
		{"truncated listing", listingOf(prunePackages[:30]...), ErrListingTooSmall},
		{"empty listing", listingOf(), ErrListingTooSmall},
		{"listing of other names", listingOf(append(slices.Clone(prunePackages[:28]), "uvicorn", "starlette", "fastapi", "anyio", "sniffio", "h11", "httpcore", "httpx", "orjson", "ujson", "aiofiles", "toml")...), ErrPruneTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pruned, err := idx.PruneAbsent(context.Background(), tc.listing)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if pruned != 0 {
				t.Errorf("pruned = %d, want 0", pruned)
			}
			if meta, fts, popular := tableCounts(t, idx); meta != 40 || fts != 40 || popular != 2 {
				t.Errorf("rows meta=%d fts=%d popular=%d changed, want 40, 40 and 2", meta, fts, popular)
			}
		})
	}
}

// createLegacyIndex writes a search database the way the code before name_norm
// did: packages_meta keyed by name, and an FTS table holding downloads.
func createLegacyIndex(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE packages_meta (name TEXT PRIMARY KEY, summary TEXT, downloads INTEGER)`,
		`CREATE INDEX idx_meta_downloads ON packages_meta(downloads DESC) WHERE downloads > 0`,
		`CREATE TABLE index_state (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE VIRTUAL TABLE packages_fts USING fts5(name, summary, downloads UNINDEXED, tokenize='porter unicode61')`,
		`INSERT INTO index_state VALUES ('schema_version', '1'), ('rebuild_count', '1')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, p := range []struct {
		name, summary string
		downloads     int64
	}{
		{"Flask", "A simple framework for building complex web applications.", 185_312_815},
		{"flask", "", 0},
		{"requests", "Python HTTP for Humans.", 1_475_670_244},
		{"pydantic_core", "", 0},
		{"ruamel.yaml", "", 0},
	} {
		if _, err := db.Exec(`INSERT INTO packages_meta VALUES (?, ?, ?)`, p.name, p.summary, p.downloads); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO packages_fts VALUES (?, ?, ?)`, p.name, p.summary, p.downloads); err != nil {
			t.Fatal(err)
		}
	}
}

// TestNewIndex_MigratesLegacyDatabase covers opening a database written before
// name_norm existed: rows and downloads survive, spellings of one project
// collapse to the one with the most downloads, the FTS tables are rebuilt, and
// the next open does not migrate again.
func TestNewIndex_MigratesLegacyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	createLegacyIndex(t, path)

	idx, err := NewIndex(path)
	if err != nil {
		t.Fatalf("NewIndex on a legacy database: %v", err)
	}
	if n, _ := idx.Count(); n != 4 {
		t.Errorf("Count = %d, want 4 (Flask and flask collapse)", n)
	}
	e, ok, _ := idx.Lookup(context.Background(), "flask")
	if !ok || e.Name != "Flask" || e.Downloads != 185_312_815 {
		t.Errorf("Lookup(flask) = %+v ok=%v, want the Flask row with 185312815 downloads", e, ok)
	}
	if got := mustSearch(t, idx, "humans", 5); len(got) != 1 || got[0].Name != "requests" || got[0].Summary != "Python HTTP for Humans." {
		t.Errorf("Search(humans) = %+v, want requests with its summary kept", got)
	}
	if matched, err := idx.UpdateDownloadsBatch([]PackageEntry{{Name: "pydantic-core", Downloads: 1_182_786_342}, {Name: "ruamel-yaml", Downloads: 179_636_282}}); err != nil || matched != 2 {
		t.Errorf("UpdateDownloadsBatch after migration matched %d (err %v), want 2", matched, err)
	}

	var version string
	if err := idx.db.QueryRow(`SELECT value FROM index_state WHERE key = 'schema_version'`).Scan(&version); err != nil || version != strconv.Itoa(ftsSchemaVersion) {
		t.Errorf("schema_version = %q (err %v), want %d", version, err, ftsSchemaVersion)
	}
	var legacy int
	if err := idx.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'packages_meta_legacy'`).Scan(&legacy); err != nil || legacy != 0 {
		t.Errorf("packages_meta_legacy still exists (count %d, err %v)", legacy, err)
	}
	before := rebuildCount(t, idx)
	idx.Close()

	idx2, err := NewIndex(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer idx2.Close()
	if after := rebuildCount(t, idx2); after != before {
		t.Errorf("rebuild_count went from %d to %d on a clean reopen", before, after)
	}
}

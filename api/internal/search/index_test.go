package search

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// sanitizeFTSQueryTests are table-driven unit tests for the sanitizer itself.
var sanitizeFTSQueryTests = []struct {
	name  string
	input string
	want  string
}{
	{"plain", "requests", "requests"},
	{"trims space", "  flask  ", "flask"},
	{"strips quotes", `test "injection`, "test injection"},
	{"strips all quotes", `"quoted"`, "quoted"},
	{"removes OR operator", "test OR *", "test *"},
	{"removes AND operator", "foo AND bar", "foo bar"},
	{"removes NOT operator", "foo NOT bar", "foo bar"},
	{"removes NEAR operator", "foo NEAR bar", "foo bar"},
	{"empty after strip", `""`, ""},
	{"only whitespace", "   ", ""},
}

func mustNewIndex(t *testing.T) *Index {
	t.Helper()
	idx, err := NewIndex(":memory:")
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { idx.Close() })
	return idx
}

func mustUpsert(t *testing.T, idx *Index, entry PackageEntry) {
	t.Helper()
	if err := idx.Upsert(entry); err != nil {
		t.Fatalf("Upsert(%q): %v", entry.Name, err)
	}
}

// TestIndexAndSearch verifies that an exact-match package ranks first among
// packages whose names share a common prefix.
func TestIndexAndSearch(t *testing.T) {
	idx := mustNewIndex(t)

	packages := []PackageEntry{
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
		{Name: "flask", Summary: "A micro web framework", Downloads: 30_000_000},
		{Name: "django", Summary: "The web framework for perfectionists", Downloads: 25_000_000},
		{Name: "request-mock", Summary: "Mock requests library", Downloads: 500_000},
	}
	for _, p := range packages {
		mustUpsert(t, idx, p)
	}

	results, err := idx.Search(t.Context(), "requests", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) < 1 {
		t.Fatalf("expected at least 1 result, got 0")
	}
	if results[0].Name != "requests" {
		t.Errorf("expected first result to be %q, got %q", "requests", results[0].Name)
	}
}

// TestSearchPrefix verifies that all prefix-matching packages are returned and
// the one with the highest download count (exact name match) ranks first.
func TestSearchPrefix(t *testing.T) {
	idx := mustNewIndex(t)

	packages := []PackageEntry{
		{Name: "flask", Summary: "A micro web framework", Downloads: 30_000_000},
		{Name: "flask-cors", Summary: "Cross-Origin Resource Sharing for Flask", Downloads: 5_000_000},
		{Name: "flask-login", Summary: "User session management for Flask", Downloads: 3_000_000},
	}
	for _, p := range packages {
		mustUpsert(t, idx, p)
	}

	results, err := idx.Search(t.Context(), "flask", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	if results[0].Name != "flask" {
		t.Errorf("expected first result to be %q (highest downloads + exact match), got %q", "flask", results[0].Name)
	}
}

// TestSanitizeFTSQuery verifies the sanitizer in isolation.
func TestSanitizeFTSQuery(t *testing.T) {
	for _, tc := range sanitizeFTSQueryTests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeFTSQuery(tc.input)
			if got != tc.want {
				t.Errorf("sanitizeFTSQuery(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// TestSearchInjection verifies that queries containing FTS5 special syntax
// do not cause errors and return sensible (possibly empty) results.
func TestSearchInjection(t *testing.T) {
	idx := mustNewIndex(t)

	packages := []PackageEntry{
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
		{Name: "flask", Summary: "A micro web framework", Downloads: 30_000_000},
	}
	for _, p := range packages {
		mustUpsert(t, idx, p)
	}

	cases := []struct {
		name  string
		query string
	}{
		{"double quote injection", `test "injection`},
		{"FTS5 OR operator", `test OR *`},
		{"FTS5 AND operator", `requests AND flask`},
		{"unbalanced quotes", `"`},
		{"only operators", `OR AND NOT`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			results, err := idx.Search(t.Context(), tc.query, 10)
			if err != nil {
				t.Errorf("Search(%q) returned error: %v", tc.query, err)
			}
			// Results may be empty or non-empty — both are valid.
			// The critical invariant is no error (no crash / parse failure).
			_ = results
		})
	}
}

// TestUpdateDownloadsBatch verifies that downloads can be updated without
// overwriting name/summary, and that search results re-rank accordingly.
func TestUpdateDownloadsBatch(t *testing.T) {
	idx := mustNewIndex(t)

	// Insert with zero downloads.
	packages := []PackageEntry{
		{Name: "flask", Summary: "A micro web framework", Downloads: 0},
		{Name: "flask-cors", Summary: "CORS for Flask", Downloads: 0},
		{Name: "flask-login", Summary: "User sessions for Flask", Downloads: 0},
	}
	if err := idx.UpsertBatch(packages); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	// Update downloads: flask-cors gets the most.
	updates := []PackageEntry{
		{Name: "flask", Downloads: 1_000_000},
		{Name: "flask-cors", Downloads: 5_000_000},
	}
	if _, err := idx.UpdateDownloadsBatch(updates); err != nil {
		t.Fatalf("UpdateDownloadsBatch: %v", err)
	}

	results, err := idx.Search(t.Context(), "flask", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	// "flask" should still be first (exact match), then flask-cors (5M), then flask-login (0).
	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	if results[0].Name != "flask" {
		t.Errorf("expected first result 'flask' (exact match), got %q", results[0].Name)
	}
	if results[1].Name != "flask-cors" {
		t.Errorf("expected second result 'flask-cors' (5M downloads), got %q", results[1].Name)
	}
	if results[1].Summary != "CORS for Flask" {
		t.Errorf("expected summary preserved after download update, got %q", results[1].Summary)
	}
}

// TestUpdateDownloadsBatch_CaseInsensitive verifies that download updates
// match packages regardless of casing (e.g. PyPI has "Flask" but the top
// packages dataset has "flask").
func TestUpdateDownloadsBatch_CaseInsensitive(t *testing.T) {
	idx := mustNewIndex(t)

	// Insert with mixed case (as PyPI Simple API returns).
	packages := []PackageEntry{
		{Name: "Flask", Summary: "A micro web framework", Downloads: 0},
		{Name: "Jinja2", Summary: "A template engine", Downloads: 0},
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 0},
	}
	if err := idx.UpsertBatch(packages); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	// Update with lowercase names (as top packages dataset returns).
	updates := []PackageEntry{
		{Name: "flask", Downloads: 220_000_000},
		{Name: "jinja2", Downloads: 300_000_000},
		{Name: "requests", Downloads: 500_000_000}, // exact match
	}
	if _, err := idx.UpdateDownloadsBatch(updates); err != nil {
		t.Fatalf("UpdateDownloadsBatch: %v", err)
	}

	// All three should have non-zero downloads.
	for _, name := range []string{"flask", "jinja2", "requests"} {
		results, err := idx.Search(t.Context(), name, 1)
		if err != nil {
			t.Fatalf("Search(%q): %v", name, err)
		}
		if len(results) == 0 {
			t.Fatalf("Search(%q): no results", name)
		}
		if results[0].Downloads == 0 {
			t.Errorf("Search(%q): expected non-zero downloads after case-insensitive update, got 0 (name in index: %q)", name, results[0].Name)
		}
	}
}

// TestUpsertBatch_NoDuplicates verifies that calling UpsertBatch multiple
// times with the same packages does not create duplicate FTS rows.
func TestUpsertBatch_NoDuplicates(t *testing.T) {
	idx := mustNewIndex(t)

	packages := []PackageEntry{
		{Name: "flask", Summary: "A web framework", Downloads: 0},
		{Name: "django", Summary: "The web framework", Downloads: 0},
	}

	// Insert twice.
	if err := idx.UpsertBatch(packages); err != nil {
		t.Fatalf("first UpsertBatch: %v", err)
	}
	if err := idx.UpsertBatch(packages); err != nil {
		t.Fatalf("second UpsertBatch: %v", err)
	}

	// Search should return exactly 1 result for "django", not 2.
	results, err := idx.Search(t.Context(), "django", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 {
		t.Errorf("expected 1 result for 'django', got %d (dupes in FTS)", len(results))
	}
}

// TestNewIndex_RebuildsFTSFromMeta verifies that opening an index with
// existing meta data rebuilds the FTS table correctly, preserving
// download counts and deduplicating any stale FTS rows.
func TestNewIndex_RebuildsFTSFromMeta(t *testing.T) {
	// Use a temp file so we can close and reopen the index.
	tmpFile := t.TempDir() + "/test.db"

	// First: create index, insert data, update downloads.
	idx1, err := NewIndex(tmpFile)
	if err != nil {
		t.Fatalf("NewIndex(1): %v", err)
	}
	if err := idx1.UpsertBatch([]PackageEntry{
		{Name: "flask", Summary: "A web framework", Downloads: 0},
		{Name: "django", Summary: "The web framework", Downloads: 0},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if _, err := idx1.UpdateDownloadsBatch([]PackageEntry{
		{Name: "flask", Downloads: 220_000_000},
		{Name: "django", Downloads: 100_000_000},
	}); err != nil {
		t.Fatalf("UpdateDownloadsBatch: %v", err)
	}
	idx1.Close()

	// Second: reopen the index (triggers FTS rebuild from meta).
	idx2, err := NewIndex(tmpFile)
	if err != nil {
		t.Fatalf("NewIndex(2): %v", err)
	}
	defer idx2.Close()

	// Search should still work and downloads should be preserved.
	results, err := idx2.Search(t.Context(), "flask", 1)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("no results after FTS rebuild")
	}
	if results[0].Name != "flask" {
		t.Errorf("expected 'flask', got %q", results[0].Name)
	}
	if results[0].Downloads != 220_000_000 {
		t.Errorf("expected downloads=220000000 after rebuild, got %d", results[0].Downloads)
	}

	// No duplicates after rebuild.
	results, _ = idx2.Search(t.Context(), "django", 10)
	if len(results) != 1 {
		t.Errorf("expected 1 result for django after rebuild, got %d", len(results))
	}
}

// rebuildCount reads the persisted rebuild counter from index_state. It is a
// direct DB read (tests live in package search) so tests can observe whether a
// rebuild actually ran on the last NewIndex open.
func rebuildCount(t *testing.T, idx *Index) int {
	t.Helper()
	var v string
	if err := idx.db.QueryRow(`SELECT value FROM index_state WHERE key = 'rebuild_count'`).Scan(&v); err != nil {
		t.Fatalf("read rebuild_count: %v", err)
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		t.Fatalf("parse rebuild_count %q: %v", v, err)
	}
	return n
}

// TestNewIndexSkipsRebuildWhenClean verifies that reopening a clean on-disk
// index does NOT rebuild the FTS table (rebuild_count stays 1) while search
// still works.
func TestNewIndexSkipsRebuildWhenClean(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "search.db")

	idx1, err := NewIndex(dsn)
	if err != nil {
		t.Fatalf("NewIndex(1): %v", err)
	}
	if err := idx1.UpsertBatch([]PackageEntry{
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
		{Name: "flask", Summary: "A micro web framework", Downloads: 30_000_000},
		{Name: "django", Summary: "The web framework", Downloads: 25_000_000},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if got := rebuildCount(t, idx1); got != 1 {
		t.Fatalf("after first open: rebuild_count = %d, want 1", got)
	}
	idx1.Close()

	idx2, err := NewIndex(dsn)
	if err != nil {
		t.Fatalf("NewIndex(2): %v", err)
	}
	defer idx2.Close()

	if got := rebuildCount(t, idx2); got != 1 {
		t.Errorf("after clean reopen: rebuild_count = %d, want 1 (skip path)", got)
	}
	results, err := idx2.Search(t.Context(), "requests", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 || results[0].Name != "requests" {
		t.Errorf("expected first result 'requests', got %+v", results)
	}
}

// TestNewIndexRebuildsOnDupe verifies that a duplicate FTS row (which makes the
// FTS count disagree with meta) is detected on reopen and cleaned by a rebuild.
func TestNewIndexRebuildsOnDupe(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "search.db")

	idx1, err := NewIndex(dsn)
	if err != nil {
		t.Fatalf("NewIndex(1): %v", err)
	}
	if err := idx1.UpsertBatch([]PackageEntry{
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
		{Name: "flask", Summary: "A micro web framework", Downloads: 30_000_000},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	// Inject a dupe directly into FTS (bypassing UpsertBatch's guard).
	if _, err := idx1.db.Exec(
		`INSERT INTO packages_fts (name, summary, keywords) VALUES (?, ?, ?)`,
		"flask", "A micro web framework", "",
	); err != nil {
		t.Fatalf("inject dupe: %v", err)
	}
	idx1.Close()

	idx2, err := NewIndex(dsn)
	if err != nil {
		t.Fatalf("NewIndex(2): %v", err)
	}
	defer idx2.Close()

	if got := rebuildCount(t, idx2); got != 2 {
		t.Errorf("after dupe reopen: rebuild_count = %d, want 2 (mismatch detected)", got)
	}
	var n int
	if err := idx2.db.QueryRow(`SELECT count(*) FROM packages_fts WHERE name = ?`, "flask").Scan(&n); err != nil {
		t.Fatalf("count fts flask: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 FTS row for 'flask' after rebuild, got %d", n)
	}
}

// TestNewIndexRebuildsOnSchemaVersionMismatch verifies that a stale stored
// schema_version forces a rebuild on reopen.
func TestNewIndexRebuildsOnSchemaVersionMismatch(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "search.db")

	idx1, err := NewIndex(dsn)
	if err != nil {
		t.Fatalf("NewIndex(1): %v", err)
	}
	if err := idx1.UpsertBatch([]PackageEntry{
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	if _, err := idx1.db.Exec(`UPDATE index_state SET value = '0' WHERE key = 'schema_version'`); err != nil {
		t.Fatalf("stale schema_version: %v", err)
	}
	idx1.Close()

	idx2, err := NewIndex(dsn)
	if err != nil {
		t.Fatalf("NewIndex(2): %v", err)
	}
	defer idx2.Close()

	if got := rebuildCount(t, idx2); got != 2 {
		t.Errorf("after schema mismatch reopen: rebuild_count = %d, want 2", got)
	}
	results, err := idx2.Search(t.Context(), "requests", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) == 0 || results[0].Name != "requests" {
		t.Errorf("expected first result 'requests', got %+v", results)
	}
}

// TestNewIndexUpsertAfterSkip verifies that upserting a new entry after a
// skip-path reopen keeps both old and new entries searchable.
func TestNewIndexUpsertAfterSkip(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "search.db")

	idx1, err := NewIndex(dsn)
	if err != nil {
		t.Fatalf("NewIndex(1): %v", err)
	}
	if err := idx1.UpsertBatch([]PackageEntry{
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	idx1.Close()

	idx2, err := NewIndex(dsn)
	if err != nil {
		t.Fatalf("NewIndex(2): %v", err)
	}
	defer idx2.Close()

	if got := rebuildCount(t, idx2); got != 1 {
		t.Fatalf("expected skip path (rebuild_count 1), got %d", got)
	}
	if err := idx2.UpsertBatch([]PackageEntry{
		{Name: "flask", Summary: "A micro web framework", Downloads: 30_000_000},
	}); err != nil {
		t.Fatalf("UpsertBatch after skip: %v", err)
	}

	for _, name := range []string{"requests", "flask"} {
		results, err := idx2.Search(t.Context(), name, 1)
		if err != nil {
			t.Fatalf("Search(%q): %v", name, err)
		}
		if len(results) == 0 || results[0].Name != name {
			t.Errorf("Search(%q): expected %q, got %+v", name, name, results)
		}
	}
}

// TestSearchEmpty verifies that searching on an empty index returns zero
// results without an error.
func TestSearchEmpty(t *testing.T) {
	idx := mustNewIndex(t)

	results, err := idx.Search(t.Context(), "nonexistent", 10)
	if err != nil {
		t.Fatalf("Search on empty index: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results, got %d", len(results))
	}
}

// TestTopByDownloads verifies that the top packages are returned in descending
// download order, filtered to only packages with downloads > 0.
func TestTopByDownloads(t *testing.T) {
	idx := mustNewIndex(t)

	packages := []PackageEntry{
		{Name: "numpy", Summary: "Scientific computing", Downloads: 80_000_000},
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
		{Name: "obscure-pkg", Summary: "Not in top list", Downloads: 0},
		{Name: "flask", Summary: "A micro web framework", Downloads: 30_000_000},
	}
	if err := idx.UpsertBatch(packages); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	results, err := idx.TopByDownloads(t.Context(), 3)
	if err != nil {
		t.Fatalf("TopByDownloads: %v", err)
	}

	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	if results[0].Name != "numpy" {
		t.Errorf("expected first result 'numpy', got %q", results[0].Name)
	}
	if results[1].Name != "requests" {
		t.Errorf("expected second result 'requests', got %q", results[1].Name)
	}
	if results[2].Name != "flask" {
		t.Errorf("expected third result 'flask', got %q", results[2].Name)
	}
	// obscure-pkg must not appear (downloads = 0)
	for _, r := range results {
		if r.Name == "obscure-pkg" {
			t.Errorf("expected 'obscure-pkg' (downloads=0) to be excluded")
		}
	}
}

// TestTopByDownloads_Empty verifies an empty result set when no packages have
// downloads > 0.
func TestTopByDownloads_Empty(t *testing.T) {
	idx := mustNewIndex(t)

	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "foo", Summary: "A package", Downloads: 0},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	results, err := idx.TopByDownloads(t.Context(), 10)
	if err != nil {
		t.Fatalf("TopByDownloads: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results, got %d", len(results))
	}
}

// TestIndexBusyTimeout verifies that the busy_timeout PRAGMA is configured to
// 5000ms so that concurrent writers wait instead of immediately returning SQLITE_BUSY.
func TestIndexBusyTimeout(t *testing.T) {
	idx := mustNewIndex(t)

	var timeout int
	if err := idx.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if timeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", timeout)
	}
}

// TestNewIndex_AtomicFTSRebuild verifies that NewIndex rebuilds the FTS table
// within a transaction so existing data is still searchable on restart.
// It also checks that duplicate FTS rows from a prior run are not carried over.
func TestNewIndex_AtomicFTSRebuild(t *testing.T) {
	tmpFile := t.TempDir() + "/atomic.db"

	// First open: seed meta + FTS with two packages.
	idx1, err := NewIndex(tmpFile)
	if err != nil {
		t.Fatalf("NewIndex(1): %v", err)
	}
	if err := idx1.UpsertBatch([]PackageEntry{
		{Name: "numpy", Summary: "Scientific computing", Downloads: 80_000_000},
		{Name: "scipy", Summary: "Scientific library", Downloads: 10_000_000},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}
	idx1.Close()

	// Second open: simulates a server restart — FTS rebuild must run inside a
	// transaction so any concurrent reader never sees "no such table".
	idx2, err := NewIndex(tmpFile)
	if err != nil {
		t.Fatalf("NewIndex(2): %v", err)
	}
	defer idx2.Close()

	// Both packages must be searchable after the rebuild.
	for _, name := range []string{"numpy", "scipy"} {
		results, err := idx2.Search(t.Context(), name, 1)
		if err != nil {
			t.Errorf("Search(%q) after atomic rebuild: %v", name, err)
			continue
		}
		if len(results) == 0 {
			t.Errorf("Search(%q) after atomic rebuild: no results", name)
			continue
		}
		if results[0].Name != name {
			t.Errorf("Search(%q): expected %q, got %q", name, name, results[0].Name)
		}
	}

	// Exactly one row per package — no duplicate FTS entries.
	for _, name := range []string{"numpy", "scipy"} {
		results, err := idx2.Search(t.Context(), name, 10)
		if err != nil {
			t.Errorf("Search(%q) duplicate check: %v", name, err)
			continue
		}
		// Each query is exact-name so should return only 1 result.
		if len(results) != 1 {
			t.Errorf("Search(%q): expected 1 result (no dupes), got %d", name, len(results))
		}
	}
}

// TestTopByDownloads_DefaultLimit verifies that calling TopByDownloads(0)
// uses the default limit of 12 and returns results in correct order.
func TestTopByDownloads_DefaultLimit(t *testing.T) {
	idx := mustNewIndex(t)

	// Insert 15 packages with non-zero downloads.
	packages := make([]PackageEntry, 15)
	for i := range packages {
		packages[i] = PackageEntry{
			Name:      "pkg-" + string(rune('a'+i)),
			Summary:   "A package",
			Downloads: int64(1000 * (15 - i)), // descending: 15000, 14000, ..., 1000
		}
	}
	if err := idx.UpsertBatch(packages); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	results, err := idx.TopByDownloads(t.Context(), 0)
	if err != nil {
		t.Fatalf("TopByDownloads(0): %v", err)
	}

	if len(results) != 12 {
		t.Errorf("TopByDownloads(0) should default to 12 results, got %d", len(results))
	}

	// Verify first result has the highest downloads.
	if results[0].Downloads != 15000 {
		t.Errorf("expected first result downloads=15000, got %d", results[0].Downloads)
	}

	// Verify ordering is descending by downloads.
	for i := 1; i < len(results); i++ {
		if results[i].Downloads > results[i-1].Downloads {
			t.Errorf("results not in descending order: results[%d]=%d > results[%d]=%d",
				i, results[i].Downloads, i-1, results[i-1].Downloads)
		}
	}
}

// TestTopByDownloadsUsesIndex verifies that the query planner uses
// idx_meta_downloads and does not fall back to a temporary B-tree sort.
func TestTopByDownloadsUsesIndex(t *testing.T) {
	idx := mustNewIndex(t)

	// Seed a few rows so the planner has something to reason about.
	if err := idx.UpsertBatch([]PackageEntry{
		{Name: "numpy", Summary: "Scientific computing", Downloads: 80_000_000},
		{Name: "requests", Summary: "HTTP for Humans", Downloads: 50_000_000},
		{Name: "flask", Summary: "A micro web framework", Downloads: 30_000_000},
		{Name: "zero-pkg", Summary: "Not in top list", Downloads: 0},
	}); err != nil {
		t.Fatalf("UpsertBatch: %v", err)
	}

	rows, err := idx.db.Query(`EXPLAIN QUERY PLAN
		SELECT name, summary, downloads FROM packages_meta
		WHERE downloads > 0 ORDER BY downloads DESC LIMIT 10`)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("columns: %v", err)
	}

	var planLines []string
	for rows.Next() {
		vals := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan: %v", err)
		}
		// detail is the last column in EXPLAIN QUERY PLAN (id, parent, notused, detail).
		detail := fmt.Sprintf("%v", vals[len(vals)-1])
		planLines = append(planLines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}

	// Combine all detail lines for assertion.
	plan := strings.Join(planLines, "\n")
	t.Logf("EXPLAIN QUERY PLAN output:\n%s", plan)

	if !strings.Contains(plan, "idx_meta_downloads") {
		t.Errorf("expected query plan to use idx_meta_downloads; got:\n%s", plan)
	}
	if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Errorf("expected no temp B-tree sort; got:\n%s", plan)
	}
}

// TestIndexLookup verifies that Lookup returns an exact-match package entry
// with case-insensitive matching, and returns ok=false for missing packages.
func TestIndexLookup(t *testing.T) {
	idx := mustNewIndex(t)

	err := idx.UpsertBatch([]PackageEntry{
		{Name: "httpx", Summary: "The next gen HTTP client", Downloads: 50000000},
		{Name: "requests", Summary: "Python HTTP for Humans", Downloads: 60000000},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Found: exact match
	entry, ok, err := idx.Lookup(t.Context(), "httpx")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !ok {
		t.Fatal("expected found, got !ok")
	}
	if entry.Name != "httpx" || entry.Downloads != 50000000 {
		t.Errorf("got %+v", entry)
	}

	// Case-insensitive (PEP 503: package names are case-insensitive)
	entry, ok, _ = idx.Lookup(t.Context(), "HTTPX")
	if !ok || entry.Name != "httpx" {
		t.Errorf("case-insensitive lookup failed, got %+v", entry)
	}

	// Not found
	_, ok, err = idx.Lookup(t.Context(), "does-not-exist")
	if err != nil {
		t.Fatalf("unexpected err on miss: %v", err)
	}
	if ok {
		t.Error("expected !ok for missing entry")
	}
}

// TestCount verifies Count reports the number of indexed packages.
func TestCount(t *testing.T) {
	idx := mustNewIndex(t)

	n, err := idx.Count()
	if err != nil {
		t.Fatalf("Count on empty index: %v", err)
	}
	if n != 0 {
		t.Errorf("Count on empty index = %d, want 0", n)
	}

	mustUpsert(t, idx, PackageEntry{Name: "httpx", Summary: "The next gen HTTP client", Downloads: 50000000})
	mustUpsert(t, idx, PackageEntry{Name: "requests", Summary: "Python HTTP for Humans", Downloads: 60000000})

	n, err = idx.Count()
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if n != 2 {
		t.Errorf("Count = %d, want 2", n)
	}
}

// Source: the cache-refresh audit. The busy timeout was set with db.Exec, which
// reaches one pooled connection, so concurrent writers on any other connection
// failed at once with SQLITE_BUSY.
func TestEveryPooledIndexConnectionHasTheBusyTimeout(t *testing.T) {
	idx, err := NewIndex(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	ctx := context.Background()
	var held []*sql.Conn
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()
	for range 6 {
		c, err := idx.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	for i, c := range held {
		var busy, synchronous int
		if err := c.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil {
			t.Fatal(err)
		}
		if busy != 5000 || synchronous != 1 {
			t.Errorf("connection %d: busy_timeout=%d synchronous=%d, want 5000 and 1 (NORMAL)", i, busy, synchronous)
		}
	}
}

func TestConcurrentIndexWritesDoNotFailWithBusy(t *testing.T) {
	idx, err := NewIndex(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	var wg sync.WaitGroup
	var failures atomic.Int32
	var first atomic.Value
	for w := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 25 {
				name := fmt.Sprintf("pkg-%d-%d", w, i)
				if err := idx.Upsert(PackageEntry{Name: name, Summary: "a package", Downloads: int64(i)}); err != nil {
					failures.Add(1)
					first.CompareAndSwap(nil, err.Error())
				}
			}
		}()
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.Errorf("%d of 150 upserts failed, first: %v", failures.Load(), first.Load())
	}
}

// The readiness check borrows 2 seconds on one pooled connection; it must go back
// with the DSN's 5000 ms, or the next query on it waits for 2 seconds instead
// when the database is locked (review of the readiness check).
func TestCheckReadyLeavesThePoolWithTheDSNBusyTimeout(t *testing.T) {
	idx, err := NewIndex(filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	idx.db.SetMaxOpenConns(1)
	ctx := context.Background()

	if _, err := idx.CheckReady(ctx); err != nil {
		t.Fatalf("CheckReady: %v", err)
	}
	conn, err := idx.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var ms int64
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	if ms != 5000 {
		t.Errorf("busy_timeout after CheckReady = %d ms, want 5000", ms)
	}
}

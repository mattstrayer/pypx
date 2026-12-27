package search

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ftsSchemaVersion identifies the FTS5 table definition. Bump it whenever the
// CREATE VIRTUAL TABLE statement (columns/tokenizer) changes to force a
// rebuild on next startup.
const ftsSchemaVersion = 1

// PackageEntry represents a package in the search index.
type PackageEntry struct {
	Name      string `json:"name"`
	Summary   string `json:"summary"`
	Downloads int64  `json:"downloads"`
}

// Index is a SQLite-backed full-text search index for packages.
type Index struct {
	db *sql.DB
}

// NewIndex opens (or creates) a SQLite database at dsn and initialises the
// FTS5 virtual table and companion meta table.
func NewIndex(dsn string) (*Index, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("search: open db: %w", err)
	}

	// Enable WAL for better concurrent read performance (no-op for :memory:).
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("search: set WAL: %w", err)
	}
	if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("search: set busy_timeout: %w", err)
	}

	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	// packages_meta holds authoritative data (name, summary, downloads).
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS packages_meta (
			name      TEXT PRIMARY KEY,
			summary   TEXT,
			downloads INTEGER
		)
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("search: create meta table: %w", err)
	}

	// Partial index: TopByDownloads filters downloads > 0 and orders DESC.
	if _, err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_meta_downloads
		ON packages_meta(downloads DESC)
		WHERE downloads > 0
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("search: create downloads index: %w", err)
	}

	// index_state records a schema version and rebuild counter so we can decide
	// whether the FTS5 table needs rebuilding, rather than dropping and
	// re-tokenising ~780K rows on every process start.
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS index_state (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("search: create index_state table: %w", err)
	}

	// The FTS5 table is authoritative once built from packages_meta. Only
	// rebuild it when it's genuinely stale: the table is missing, the schema
	// version changed, or its row count disagrees with packages_meta (which
	// catches historical dupes — dupes inflate the FTS count — or missing rows).
	// UpsertBatch keeps meta and FTS in lock-step, so a normal restart skips
	// this entirely and cold start becomes O(1).
	needsRebuild, err := ftsNeedsRebuild(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	if needsRebuild {
		if err := rebuildFTS(db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	return &Index{db: db}, nil
}

// ftsNeedsRebuild reports whether the FTS5 table must be dropped and rebuilt
// from packages_meta. It checks table existence first (querying a missing
// packages_fts would error), then the stored schema version, then the row
// counts.
func ftsNeedsRebuild(db *sql.DB) (bool, error) {
	var ftsExists int
	if err := db.QueryRow(`
		SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'packages_fts'
	`).Scan(&ftsExists); err != nil {
		return false, fmt.Errorf("search: check fts existence: %w", err)
	}
	if ftsExists == 0 {
		return true, nil
	}

	var storedVersion string
	err := db.QueryRow(`SELECT value FROM index_state WHERE key = 'schema_version'`).Scan(&storedVersion)
	if errors.Is(err, sql.ErrNoRows) || storedVersion != strconv.Itoa(ftsSchemaVersion) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("search: read schema_version: %w", err)
	}

	var ftsCount, metaCount int64
	if err := db.QueryRow(`SELECT count(*) FROM packages_fts`).Scan(&ftsCount); err != nil {
		return false, fmt.Errorf("search: count fts rows: %w", err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM packages_meta`).Scan(&metaCount); err != nil {
		return false, fmt.Errorf("search: count meta rows: %w", err)
	}
	return ftsCount != metaCount, nil
}

// rebuildFTS drops and recreates the FTS5 table from packages_meta and persists
// the schema-version marker plus an incremented rebuild counter, all inside a
// single transaction so concurrent readers either see the old table or the new
// one — never "no such table".
func rebuildFTS(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin fts rebuild tx: %w", err)
	}

	if _, err := tx.Exec(`DROP TABLE IF EXISTS packages_fts`); err != nil {
		tx.Rollback() //nolint:errcheck
		return fmt.Errorf("search: drop fts table: %w", err)
	}

	if _, err := tx.Exec(`
		CREATE VIRTUAL TABLE packages_fts USING fts5(
			name,
			summary,
			downloads UNINDEXED,
			tokenize='porter unicode61'
		)
	`); err != nil {
		tx.Rollback() //nolint:errcheck
		return fmt.Errorf("search: create fts table: %w", err)
	}

	// Populate FTS from existing meta data (fast local copy, no network).
	if _, err := tx.Exec(`
		INSERT INTO packages_fts (name, summary, downloads)
		SELECT name, summary, downloads FROM packages_meta
	`); err != nil {
		tx.Rollback() //nolint:errcheck
		return fmt.Errorf("search: populate fts from meta: %w", err)
	}

	if _, err := tx.Exec(`
		INSERT INTO index_state (key, value) VALUES ('schema_version', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, strconv.Itoa(ftsSchemaVersion)); err != nil {
		tx.Rollback() //nolint:errcheck
		return fmt.Errorf("search: persist schema_version: %w", err)
	}

	if _, err := tx.Exec(`
		INSERT INTO index_state (key, value) VALUES ('rebuild_count', '1')
		ON CONFLICT(key) DO UPDATE SET value =
			CAST(CAST(COALESCE(index_state.value, '0') AS INTEGER) + 1 AS TEXT)
	`); err != nil {
		tx.Rollback() //nolint:errcheck
		return fmt.Errorf("search: increment rebuild_count: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("search: commit fts rebuild: %w", err)
	}
	return nil
}

// Upsert inserts or replaces a package in both the meta and FTS tables.
func (idx *Index) Upsert(entry PackageEntry) error {
	return idx.UpsertBatch([]PackageEntry{entry})
}

// UpsertBatch inserts new packages into both the meta and FTS tables,
// skipping any that already exist. Only inserts into FTS when the meta row
// is new (FTS5 tables have no unique constraint, so we guard against dupes
// by checking the meta INSERT result).
func (idx *Index) UpsertBatch(entries []PackageEntry) error {
	if len(entries) == 0 {
		return nil
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	metaStmt, err := tx.Prepare(`INSERT OR IGNORE INTO packages_meta (name, summary, downloads) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("search: prepare meta: %w", err)
	}
	defer func() { _ = metaStmt.Close() }()

	ftsStmt, err := tx.Prepare(`INSERT INTO packages_fts (name, summary, downloads) VALUES (?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("search: prepare fts: %w", err)
	}
	defer func() { _ = ftsStmt.Close() }()

	for _, e := range entries {
		res, err := metaStmt.Exec(e.Name, e.Summary, e.Downloads)
		if err != nil {
			return fmt.Errorf("search: upsert meta %q: %w", e.Name, err)
		}
		// Only insert into FTS if the meta row was actually inserted (not ignored).
		if n, _ := res.RowsAffected(); n > 0 {
			if _, err := ftsStmt.Exec(e.Name, e.Summary, e.Downloads); err != nil {
				return fmt.Errorf("search: insert fts %q: %w", e.Name, err)
			}
		}
	}

	return tx.Commit()
}

// sanitizeFTSQuery strips characters and keywords that have special meaning in
// FTS5 MATCH expressions so that raw user input cannot inject query syntax.
//
// Strategy:
//  1. Trim surrounding whitespace.
//  2. Remove double-quotes (they delimit FTS5 phrases; unbalanced quotes cause
//     parse errors).
//  3. Remove the FTS5 boolean/proximity operators OR, AND, NOT and NEAR (case-
//     insensitive, whole-word).  These are always upper-case in FTS5 syntax but
//     we normalise to be safe.
func sanitizeFTSQuery(q string) string {
	q = strings.TrimSpace(q)
	// Strip all double-quote characters to prevent phrase-injection.
	q = strings.ReplaceAll(q, `"`, "")
	// Remove FTS5 operator keywords (whole word, case-insensitive).
	for _, op := range []string{"OR", "AND", "NOT", "NEAR"} {
		// Replace both upper and lower case variants surrounded by word
		// boundaries (spaces or start/end of string).
		q = strings.ReplaceAll(q, " "+op+" ", " ")
		q = strings.ReplaceAll(q, " "+strings.ToLower(op)+" ", " ")
	}
	return strings.TrimSpace(q)
}

// Search performs a prefix-aware full-text search and returns up to limit
// results ordered by exact-name match first, then downloads descending. When
// ctx ends, SQLite stops the query and Search returns ctx's error.
func (idx *Index) Search(ctx context.Context, query string, limit int) ([]PackageEntry, error) {
	if limit <= 0 {
		limit = 10
	}

	// Sanitize user input before embedding in the FTS5 MATCH expression.
	clean := sanitizeFTSQuery(query)
	if clean == "" {
		return nil, nil
	}

	// Wrap in quotes and append * for prefix matching (typeahead behaviour).
	// sqlite fts5 treats "foo"* as a prefix query on the phrase "foo".
	ftsQuery := fmt.Sprintf(`"%s"*`, clean)

	rows, err := idx.db.QueryContext(ctx, `
		SELECT m.name, m.summary, m.downloads
		FROM packages_fts f
		JOIN packages_meta m ON m.name = f.name
		WHERE packages_fts MATCH ?
		ORDER BY
			CASE WHEN lower(m.name) = lower(?) THEN 0 ELSE 1 END,
			m.downloads DESC
		LIMIT ?
	`, ftsQuery, query, limit)
	if err != nil {
		return nil, fmt.Errorf("search: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []PackageEntry
	for rows.Next() {
		var e PackageEntry
		if err := rows.Scan(&e.Name, &e.Summary, &e.Downloads); err != nil {
			return nil, fmt.Errorf("search: scan: %w", err)
		}
		results = append(results, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: rows: %w", err)
	}

	return results, nil
}

// TopByDownloads returns the top limit packages ordered by downloads descending,
// excluding packages with zero downloads (those not yet synced from the top
// packages dataset).
func (idx *Index) TopByDownloads(ctx context.Context, limit int) ([]PackageEntry, error) {
	if limit <= 0 {
		limit = 12
	}

	rows, err := idx.db.QueryContext(ctx, `
		SELECT name, summary, downloads
		FROM packages_meta
		WHERE downloads > 0
		ORDER BY downloads DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("search: top by downloads: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []PackageEntry
	for rows.Next() {
		var e PackageEntry
		if err := rows.Scan(&e.Name, &e.Summary, &e.Downloads); err != nil {
			return nil, fmt.Errorf("search: top by downloads scan: %w", err)
		}
		results = append(results, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: top by downloads rows: %w", err)
	}
	if results == nil {
		results = []PackageEntry{}
	}
	return results, nil
}

// UpdateDownloadsBatch updates only the downloads column for existing packages.
// It tries an exact-case match first, then falls back to case-insensitive for
// packages like "Flask" (PyPI) vs "flask" (top packages dataset).
func (idx *Index) UpdateDownloadsBatch(entries []PackageEntry) error {
	if len(entries) == 0 {
		return nil
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	exactStmt, err := tx.Prepare(`UPDATE packages_meta SET downloads = ? WHERE name = ?`)
	if err != nil {
		return fmt.Errorf("search: prepare update downloads: %w", err)
	}
	defer func() { _ = exactStmt.Close() }()

	ciStmt, err := tx.Prepare(`UPDATE packages_meta SET downloads = ? WHERE name = ? COLLATE NOCASE`)
	if err != nil {
		return fmt.Errorf("search: prepare update downloads ci: %w", err)
	}
	defer func() { _ = ciStmt.Close() }()

	for _, e := range entries {
		res, err := exactStmt.Exec(e.Downloads, e.Name)
		if err != nil {
			return fmt.Errorf("search: update downloads %q: %w", e.Name, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// Exact match missed — try case-insensitive.
			if _, err := ciStmt.Exec(e.Downloads, e.Name); err != nil {
				return fmt.Errorf("search: update downloads ci %q: %w", e.Name, err)
			}
		}
	}

	return tx.Commit()
}

// UpdateSummariesBatch updates the summary column for existing packages in
// both the meta and FTS tables. Used by the worker to backfill summaries for
// the top packages, since the simple-index sync only knows package names.
func (idx *Index) UpdateSummariesBatch(entries []PackageEntry) error {
	if len(entries) == 0 {
		return nil
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	metaStmt, err := tx.Prepare(`UPDATE packages_meta SET summary = ? WHERE name = ?`)
	if err != nil {
		return fmt.Errorf("search: prepare update summary meta: %w", err)
	}
	defer func() { _ = metaStmt.Close() }()

	ftsStmt, err := tx.Prepare(`UPDATE packages_fts SET summary = ? WHERE name = ?`)
	if err != nil {
		return fmt.Errorf("search: prepare update summary fts: %w", err)
	}
	defer func() { _ = ftsStmt.Close() }()

	for _, e := range entries {
		if _, err := metaStmt.Exec(e.Summary, e.Name); err != nil {
			return fmt.Errorf("search: update summary meta %q: %w", e.Name, err)
		}
		if _, err := ftsStmt.Exec(e.Summary, e.Name); err != nil {
			return fmt.Errorf("search: update summary fts %q: %w", e.Name, err)
		}
	}

	return tx.Commit()
}

// Lookup returns the indexed entry for an exact package-name match. Match is
// case-insensitive (PEP 503 normalization is the caller's responsibility for
// non-ASCII normalization, but lowercase comparison handles ASCII).
// Returns ok=false when the package is not in the index (no error).
func (idx *Index) Lookup(ctx context.Context, name string) (PackageEntry, bool, error) {
	row := idx.db.QueryRowContext(ctx, `
		SELECT name, summary, downloads
		FROM packages_meta
		WHERE lower(name) = lower(?)
		LIMIT 1
	`, name)
	var entry PackageEntry
	err := row.Scan(&entry.Name, &entry.Summary, &entry.Downloads)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PackageEntry{}, false, nil
		}
		return PackageEntry{}, false, fmt.Errorf("search: lookup: %w", err)
	}
	return entry, true, nil
}

// Count returns the number of packages currently in the index.
func (idx *Index) Count() (int, error) {
	var n int
	if err := idx.db.QueryRow(`SELECT count(*) FROM packages_meta`).Scan(&n); err != nil {
		return 0, fmt.Errorf("search: count: %w", err)
	}
	return n, nil
}

// Close releases the underlying database connection.
func (idx *Index) Close() error {
	return idx.db.Close()
}

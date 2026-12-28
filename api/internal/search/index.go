package search

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pypx/api/internal/sqlitedsn"
	"modernc.org/sqlite"
)

// ftsSchemaVersion identifies the FTS5 table definitions and the packages_meta
// layout they are keyed to. Bump it whenever a CREATE VIRTUAL TABLE statement
// (columns, tokenizer, prefix indexes) changes to force a rebuild on next
// startup.
const ftsSchemaVersion = 2

const (
	// maxSummaryLen and maxKeywordsLen bound the text stored per package so a
	// hostile or careless project cannot bloat the index. PyPI itself caps
	// summaries at 512 characters.
	maxSummaryLen  = 512
	maxKeywordsLen = 512

	// detailsFreshFor is how long UpsertDetails treats an unchanged package as
	// already recorded, so frequent page fetches do not become writes.
	detailsFreshFor = 24 * time.Hour

	// pruneMinListing is the share of the current index a listing must cover
	// before PruneAbsent trusts it, and pruneMaxFraction caps how much of the
	// index one prune may remove. Together they stop a truncated or bogus
	// listing from emptying the index.
	pruneMinListing  = 0.9
	pruneMaxFraction = 0.1
	pruneMinCap      = 10
	pruneBatch       = 500

	// maxSearchResults caps how many rows one Search returns and how far its
	// queries read, whoever calls it.
	maxSearchResults = 100

	// searchResultsHint is the initial capacity of a Search's result slice and
	// dedupe map: a typeahead asks for 5 to 20 rows.
	searchResultsHint = 20
)

// ErrListingTooSmall is returned by PruneAbsent when the listing covers too
// little of the index to be trusted as complete.
var ErrListingTooSmall = errors.New("search: listing too small to prune against")

// ErrPruneTooLarge is returned by PruneAbsent when removing every absent name
// would delete more of the index than one prune may.
var ErrPruneTooLarge = errors.New("search: prune would remove too much of the index")

// PackageEntry represents a package in the search index.
type PackageEntry struct {
	Name      string `json:"name"`
	Summary   string `json:"summary"`
	Downloads int64  `json:"downloads"`
}

// PackageDetails is the searchable text PyPI publishes for a package.
type PackageDetails struct {
	Name     string
	Summary  string
	Keywords string
}

// Index is a SQLite-backed full-text search index for packages.
type Index struct {
	db *sql.DB
}

// NormalizeName applies the PEP 503 name normalization: lowercase, with every
// run of '-', '_' and '.' collapsed to one '-'. The downloads dataset lists
// normalized names while PyPI's simple index lists registered ones
// (pydantic_core, ruamel.yaml), so the two only meet on this form.
func NormalizeName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	sep := false
	for _, r := range strings.ToLower(name) {
		if r == '-' || r == '_' || r == '.' {
			sep = true
			continue
		}
		if sep {
			b.WriteByte('-')
			sep = false
		}
		b.WriteRune(r)
	}
	if sep {
		b.WriteByte('-')
	}
	return b.String()
}

// queryName is NormalizeName for text a visitor typed: whitespace between
// words stands for the hyphen a package name would use ("scikit learn").
func queryName(q string) string {
	return NormalizeName(strings.Join(strings.Fields(q), "-"))
}

// normalizeFunc is the SQL name of NormalizeName, so the one-time migration of
// a million rows normalizes inside SQLite instead of round-tripping each row.
const normalizeFunc = "pypx_normalize_name"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(normalizeFunc, 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		name, _ := args[0].(string)
		return NormalizeName(name), nil
	})
}

// NewIndex opens (or creates) a SQLite database at dsn and initialises the
// packages_meta table and the FTS5 tables built from it.
func NewIndex(dsn string) (*Index, error) {
	db, err := sql.Open("sqlite", sqlitedsn.WriteTx(dsn))
	if err != nil {
		return nil, fmt.Errorf("search: open db: %w", err)
	}

	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := migrateMeta(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	// index_state records a schema version and rebuild counter so we can decide
	// whether the FTS5 tables need rebuilding, rather than dropping and
	// re-tokenising ~980K rows on every process start.
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS index_state (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("search: create index_state table: %w", err)
	}

	// The FTS5 tables are authoritative once built from packages_meta. Only
	// rebuild them when they are genuinely stale: a table is missing, the schema
	// version changed, or a row count disagrees with packages_meta (which
	// catches historical dupes — dupes inflate the FTS count — or missing rows).
	// Every writer keeps meta and FTS in lock-step, so a normal restart skips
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

const metaSchema = `
	CREATE TABLE %s (
		id         INTEGER PRIMARY KEY,
		name       TEXT    NOT NULL,
		name_norm  TEXT    NOT NULL,
		summary    TEXT    NOT NULL DEFAULT '',
		keywords   TEXT    NOT NULL DEFAULT '',
		downloads  INTEGER NOT NULL DEFAULT 0,
		details_at INTEGER NOT NULL DEFAULT 0
	)
`

// execer is satisfied by *sql.DB and *sql.Tx.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// createMetaIndexes creates the indexes packages_meta needs. The unique
// name_norm index doubles as the lookup path for downloads matching and exact
// hits, and as the guard that keeps two spellings of one project out.
func createMetaIndexes(db execer) error {
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_meta_name_norm ON packages_meta(name_norm)`); err != nil {
		return fmt.Errorf("search: create name_norm index: %w", err)
	}
	// Partial index: TopByDownloads filters downloads > 0 and orders DESC.
	if _, err := db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_meta_downloads
		ON packages_meta(downloads DESC)
		WHERE downloads > 0
	`); err != nil {
		return fmt.Errorf("search: create downloads index: %w", err)
	}
	return nil
}

// migrateMeta creates packages_meta, or moves a table written before name_norm
// existed to the current layout.
func migrateMeta(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(packages_meta)`)
	if err != nil {
		return fmt.Errorf("search: read meta columns: %w", err)
	}
	var hasTable, hasNorm bool
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("search: scan meta columns: %w", err)
		}
		hasTable = true
		if name == "name_norm" {
			hasNorm = true
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("search: read meta columns: %w", err)
	}

	switch {
	case !hasTable:
		if _, err := db.Exec(fmt.Sprintf(metaSchema, "packages_meta")); err != nil {
			return fmt.Errorf("search: create meta table: %w", err)
		}
		return createMetaIndexes(db)
	case hasNorm:
		return createMetaIndexes(db)
	default:
		return migrateLegacyMeta(db)
	}
}

// migrateLegacyMeta copies a packages_meta keyed by name into the current
// layout inside one transaction. Spellings that normalize to one name collapse
// to a single row: the one with the most downloads, and among equals the newest.
// The FTS tables are dropped because their rowids referred to the old table;
// ftsNeedsRebuild then sees them missing and rebuilds them.
func migrateLegacyMeta(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin meta migration: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	steps := []string{
		`DROP INDEX IF EXISTS idx_meta_downloads`,
		`ALTER TABLE packages_meta RENAME TO packages_meta_legacy`,
		fmt.Sprintf(metaSchema, "packages_meta"),
		`CREATE UNIQUE INDEX idx_meta_name_norm ON packages_meta(name_norm)`,
	}
	for _, s := range steps {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("search: migrate meta: %w", err)
		}
	}

	// Highest downloads first, so INSERT OR IGNORE keeps that spelling when
	// two collide on the unique name_norm index.
	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO packages_meta (name, name_norm, summary, downloads)
		SELECT name, ` + normalizeFunc + `(name), COALESCE(summary, ''), COALESCE(downloads, 0)
		FROM packages_meta_legacy
		ORDER BY COALESCE(downloads, 0) DESC, rowid DESC
	`); err != nil {
		return fmt.Errorf("search: copy legacy meta: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM packages_meta WHERE name_norm = ''`); err != nil {
		return fmt.Errorf("search: drop unnamed legacy meta: %w", err)
	}

	for _, s := range []string{
		`DROP TABLE packages_meta_legacy`,
		`DROP TABLE IF EXISTS packages_fts`,
		`DROP TABLE IF EXISTS popular_fts`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("search: finish meta migration: %w", err)
		}
	}
	if err := createMetaIndexes(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("search: commit meta migration: %w", err)
	}
	return nil
}

// ftsNeedsRebuild reports whether the FTS5 tables must be dropped and rebuilt
// from packages_meta. It checks table existence first (querying a missing
// table would error), then the stored schema version, then the row counts.
func ftsNeedsRebuild(db *sql.DB) (bool, error) {
	var ftsExists int
	if err := db.QueryRow(`
		SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name IN ('packages_fts', 'popular_fts')
	`).Scan(&ftsExists); err != nil {
		return false, fmt.Errorf("search: check fts existence: %w", err)
	}
	if ftsExists < 2 {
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

	var ftsCount, metaCount, popularCount, popularMeta int64
	for _, q := range []struct {
		sql string
		dst *int64
	}{
		{`SELECT count(*) FROM packages_fts`, &ftsCount},
		{`SELECT count(*) FROM packages_meta`, &metaCount},
		{`SELECT count(*) FROM popular_fts`, &popularCount},
		{`SELECT count(*) FROM packages_meta WHERE downloads > 0`, &popularMeta},
	} {
		if err := db.QueryRow(q.sql).Scan(q.dst); err != nil {
			return false, fmt.Errorf("search: count rows: %w", err)
		}
	}
	return ftsCount != metaCount || popularCount != popularMeta, nil
}

// rebuildFTS drops and recreates the FTS5 tables from packages_meta and persists
// the schema-version marker plus an incremented rebuild counter, all inside a
// single transaction so concurrent readers either see the old tables or the new
// ones — never "no such table".
//
// Both tables use packages_meta.id as their rowid. packages_fts holds every
// package and has prefix indexes for 1-3 character prefixes, so a short
// typeahead query reads its first rows straight off the index. popular_fts
// holds only packages with downloads, a few thousand rows, so ordering its
// matches by downloads is cheap.
func rebuildFTS(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin fts rebuild tx: %w", err)
	}

	steps := []struct{ what, sql string }{
		{"drop fts table", `DROP TABLE IF EXISTS packages_fts`},
		{"drop popular table", `DROP TABLE IF EXISTS popular_fts`},
		{"create fts table", `
			CREATE VIRTUAL TABLE packages_fts USING fts5(
				name,
				summary,
				keywords,
				tokenize='porter unicode61',
				prefix='1 2 3'
			)`},
		{"create popular table", `
			CREATE VIRTUAL TABLE popular_fts USING fts5(
				name,
				summary,
				keywords,
				tokenize='porter unicode61'
			)`},
		// Populate FTS from existing meta data (fast local copy, no network).
		{"populate fts from meta", `
			INSERT INTO packages_fts (rowid, name, summary, keywords)
			SELECT id, name, summary, keywords FROM packages_meta ORDER BY id`},
		{"populate popular from meta", `
			INSERT INTO popular_fts (rowid, name, summary, keywords)
			SELECT id, name, summary, keywords FROM packages_meta WHERE downloads > 0 ORDER BY id`},
	}
	for _, s := range steps {
		if _, err := tx.Exec(s.sql); err != nil {
			tx.Rollback() //nolint:errcheck
			return fmt.Errorf("search: %s: %w", s.what, err)
		}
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

// truncate shortens s to at most n bytes without splitting a rune.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// insertFTS adds one package to packages_fts and, when it has downloads, to
// popular_fts, under the packages_meta id.
func insertFTS(tx *sql.Tx, id int64, name, summary, keywords string, popular bool) error {
	if _, err := tx.Exec(`INSERT INTO packages_fts (rowid, name, summary, keywords) VALUES (?, ?, ?, ?)`, id, name, summary, keywords); err != nil {
		return fmt.Errorf("insert fts %q: %w", name, err)
	}
	if popular {
		if _, err := tx.Exec(`INSERT INTO popular_fts (rowid, name, summary, keywords) VALUES (?, ?, ?, ?)`, id, name, summary, keywords); err != nil {
			return fmt.Errorf("insert popular %q: %w", name, err)
		}
	}
	return nil
}

// Upsert inserts a package into the meta and FTS tables unless it exists.
func (idx *Index) Upsert(entry PackageEntry) error {
	return idx.UpsertBatch([]PackageEntry{entry})
}

// UpsertBatch inserts new packages into the meta and FTS tables, skipping any
// that already exist under the same normalized name. Only inserts into FTS
// when the meta row is new (FTS5 tables have no unique constraint, so we guard
// against dupes by checking the meta INSERT result).
func (idx *Index) UpsertBatch(entries []PackageEntry) error {
	if len(entries) == 0 {
		return nil
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	metaStmt, err := tx.Prepare(`INSERT OR IGNORE INTO packages_meta (name, name_norm, summary, downloads) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("search: prepare meta: %w", err)
	}
	defer func() { _ = metaStmt.Close() }()

	ftsStmt, err := tx.Prepare(`INSERT INTO packages_fts (rowid, name, summary, keywords) VALUES (?, ?, ?, '')`)
	if err != nil {
		return fmt.Errorf("search: prepare fts: %w", err)
	}
	defer func() { _ = ftsStmt.Close() }()

	for _, e := range entries {
		norm := NormalizeName(e.Name)
		if norm == "" {
			continue
		}
		summary := truncate(e.Summary, maxSummaryLen)
		res, err := metaStmt.Exec(e.Name, norm, summary, e.Downloads)
		if err != nil {
			return fmt.Errorf("search: upsert meta %q: %w", e.Name, err)
		}
		// Only insert into FTS if the meta row was actually inserted (not ignored).
		if n, _ := res.RowsAffected(); n > 0 {
			id, err := res.LastInsertId()
			if err != nil {
				return fmt.Errorf("search: meta id %q: %w", e.Name, err)
			}
			if _, err := ftsStmt.Exec(id, e.Name, summary); err != nil {
				return fmt.Errorf("search: insert fts %q: %w", e.Name, err)
			}
			if e.Downloads > 0 {
				if _, err := tx.Exec(`INSERT INTO popular_fts (rowid, name, summary, keywords) VALUES (?, ?, ?, '')`, id, e.Name, summary); err != nil {
					return fmt.Errorf("search: insert popular %q: %w", e.Name, err)
				}
			}
		}
	}

	return tx.Commit()
}

// metaRow is the part of a packages_meta row the writers compare and copy.
type metaRow struct {
	id        int64
	name      string
	summary   string
	keywords  string
	downloads int64
	detailsAt int64
}

// findMetaSQL reads a row by its normalized name through idx_meta_name_norm,
// never by a scan.
const findMetaSQL = `
	SELECT id, name, summary, keywords, downloads, details_at
	FROM packages_meta WHERE name_norm = ?
`

// findMeta returns the row stored under the normalized form of name.
func findMeta(tx *sql.Tx, name string) (metaRow, bool, error) {
	var r metaRow
	err := tx.QueryRow(findMetaSQL, NormalizeName(name)).Scan(&r.id, &r.name, &r.summary, &r.keywords, &r.downloads, &r.detailsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return metaRow{}, false, nil
	}
	if err != nil {
		return metaRow{}, false, err
	}
	return r, true, nil
}

// setFTSText rewrites the searchable text of an existing package in both FTS
// tables by rowid, so the cost does not depend on the index size.
func setFTSText(tx *sql.Tx, r metaRow, summary, keywords string) error {
	if _, err := tx.Exec(`UPDATE packages_fts SET summary = ?, keywords = ? WHERE rowid = ?`, summary, keywords, r.id); err != nil {
		return fmt.Errorf("update fts %q: %w", r.name, err)
	}
	if r.downloads > 0 {
		if _, err := tx.Exec(`UPDATE popular_fts SET summary = ?, keywords = ? WHERE rowid = ?`, summary, keywords, r.id); err != nil {
			return fmt.Errorf("update popular %q: %w", r.name, err)
		}
	}
	return nil
}

// UpsertDetails records the summary and keywords PyPI published for a package,
// adding the package to the index when it is not there. It writes nothing when
// the text is unchanged and was recorded recently, so calling it on every page
// fetch is cheap.
func (idx *Index) UpsertDetails(d PackageDetails, now time.Time) error {
	if NormalizeName(d.Name) == "" {
		return nil
	}
	summary := truncate(d.Summary, maxSummaryLen)
	keywords := truncate(d.Keywords, maxKeywordsLen)

	tx, err := idx.db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	r, found, err := findMeta(tx, d.Name)
	if err != nil {
		return fmt.Errorf("search: find %q: %w", d.Name, err)
	}
	switch {
	case !found:
		res, err := tx.Exec(`
			INSERT INTO packages_meta (name, name_norm, summary, keywords, details_at)
			VALUES (?, ?, ?, ?, ?)
		`, d.Name, NormalizeName(d.Name), summary, keywords, now.Unix())
		if err != nil {
			return fmt.Errorf("search: insert %q: %w", d.Name, err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("search: meta id %q: %w", d.Name, err)
		}
		if err := insertFTS(tx, id, d.Name, summary, keywords, false); err != nil {
			return fmt.Errorf("search: %w", err)
		}
	case r.summary == summary && r.keywords == keywords && now.Unix()-r.detailsAt < int64(detailsFreshFor/time.Second):
		return nil
	default:
		if _, err := tx.Exec(`UPDATE packages_meta SET summary = ?, keywords = ?, details_at = ? WHERE id = ?`, summary, keywords, now.Unix(), r.id); err != nil {
			return fmt.Errorf("search: update %q: %w", d.Name, err)
		}
		if r.summary != summary || r.keywords != keywords {
			if err := setFTSText(tx, r, summary, keywords); err != nil {
				return fmt.Errorf("search: %w", err)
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

// popularSQL orders the matches among packages with downloads, a table of a few
// thousand rows, so the sort stays small whatever the query matches.
const popularSQL = `
	SELECT m.id, m.name, m.summary, m.downloads
	FROM popular_fts p
	JOIN packages_meta m ON m.id = p.rowid
	WHERE popular_fts MATCH ?
	ORDER BY m.downloads DESC, m.id
	LIMIT ?
`

// fillSQL reads matches from the full table in index order with no ORDER BY, so
// it stops at LIMIT instead of ranking every match.
const fillSQL = `
	SELECT m.id, m.name, m.summary, m.downloads
	FROM packages_fts f
	JOIN packages_meta m ON m.id = f.rowid
	WHERE packages_fts MATCH ?
	LIMIT ?
`

// Search performs a prefix-aware full-text search and returns up to limit
// results: the package whose normalized name equals the query first, then
// packages with downloads ordered by downloads descending, then — only when
// those leave room — packages without downloads in index order.
//
// A one-letter query matches 150K names, and ordering that many by downloads
// costs hundreds of milliseconds. Ordering is therefore limited to popular_fts,
// whose few thousand rows are all that ever need ordering, and the full table
// is read only to fill the remainder, with no ORDER BY, so it stops at LIMIT.
// The query stops when ctx is done.
func (idx *Index) Search(ctx context.Context, query string, limit int) ([]PackageEntry, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > maxSearchResults {
		limit = maxSearchResults
	}

	// Sanitize user input before embedding in the FTS5 MATCH expression.
	clean := sanitizeFTSQuery(query)
	if clean == "" {
		return nil, nil
	}

	// Wrap in quotes and append * for prefix matching (typeahead behaviour).
	// sqlite fts5 treats "foo"* as a prefix query on the phrase "foo".
	ftsQuery := fmt.Sprintf(`"%s"*`, clean)

	// Sized by a constant, not by limit: code scanning does not accept a clamp
	// by assignment as a bound, and at most maxSearchResults rows are added.
	results := make([]PackageEntry, 0, searchResultsHint)
	taken := make(map[int64]struct{}, searchResultsHint)
	add := func(id int64, e PackageEntry) {
		if _, dup := taken[id]; dup || len(results) >= limit {
			return
		}
		taken[id] = struct{}{}
		results = append(results, e)
	}

	if key := queryName(query); key != "" {
		var id int64
		var e PackageEntry
		err := idx.db.QueryRowContext(ctx, `
			SELECT id, name, summary, downloads FROM packages_meta WHERE name_norm = ?
		`, key).Scan(&id, &e.Name, &e.Summary, &e.Downloads)
		switch {
		case err == nil:
			add(id, e)
		case !errors.Is(err, sql.ErrNoRows):
			return nil, fmt.Errorf("search: exact lookup: %w", err)
		}
	}

	if err := idx.collect(ctx, popularSQL, ftsQuery, limit, add); err != nil {
		return nil, err
	}

	if len(results) < limit {
		// Each of the len(results) rows already taken can come back once more,
		// so limit rows are enough to still find limit-len(results) new ones.
		if err := idx.collect(ctx, fillSQL, ftsQuery, limit, add); err != nil {
			return nil, err
		}
	}

	if len(results) == 0 {
		return nil, nil
	}
	return results, nil
}

// collect runs a query that returns id, name, summary and downloads and hands
// each row to add. It closes its rows before returning, so no cursor is open
// when the next query runs.
func (idx *Index) collect(ctx context.Context, query, ftsQuery string, limit int, add func(int64, PackageEntry)) error {
	rows, err := idx.db.QueryContext(ctx, query, ftsQuery, limit)
	if err != nil {
		return fmt.Errorf("search: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id int64
		var e PackageEntry
		if err := rows.Scan(&id, &e.Name, &e.Summary, &e.Downloads); err != nil {
			return fmt.Errorf("search: scan: %w", err)
		}
		add(id, e)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("search: rows: %w", err)
	}
	return nil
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

// UpdateDownloadsBatch sets downloads for existing packages and returns how
// many entries matched one. Entries match on the PEP 503 normalized name, so
// the dataset's pydantic-core finds the registered pydantic_core. A package
// that gains downloads joins popular_fts; one that loses them leaves it.
func (idx *Index) UpdateDownloadsBatch(entries []PackageEntry) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("search: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	matched := 0
	for _, e := range entries {
		r, found, err := findMeta(tx, e.Name)
		if err != nil {
			return 0, fmt.Errorf("search: find %q: %w", e.Name, err)
		}
		if !found {
			continue
		}
		matched++
		if r.downloads == e.Downloads {
			continue
		}
		if _, err := tx.Exec(`UPDATE packages_meta SET downloads = ? WHERE id = ?`, e.Downloads, r.id); err != nil {
			return 0, fmt.Errorf("search: update downloads %q: %w", e.Name, err)
		}
		switch {
		case r.downloads == 0 && e.Downloads > 0:
			if _, err := tx.Exec(`INSERT INTO popular_fts (rowid, name, summary, keywords) VALUES (?, ?, ?, ?)`, r.id, r.name, r.summary, r.keywords); err != nil {
				return 0, fmt.Errorf("search: add popular %q: %w", e.Name, err)
			}
		case r.downloads > 0 && e.Downloads == 0:
			if _, err := tx.Exec(`DELETE FROM popular_fts WHERE rowid = ?`, r.id); err != nil {
				return 0, fmt.Errorf("search: drop popular %q: %w", e.Name, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("search: commit downloads: %w", err)
	}
	return matched, nil
}

// UpdateDetailsBatch records PyPI's summary and keywords for existing
// packages, stamping each with now so StaleDetails skips it until it ages.
// Names the index does not hold are ignored. Used by the worker to backfill the
// popular packages, since the simple-index sync only knows names.
func (idx *Index) UpdateDetailsBatch(details []PackageDetails, now time.Time) error {
	if len(details) == 0 {
		return nil
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return fmt.Errorf("search: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	for _, d := range details {
		r, found, err := findMeta(tx, d.Name)
		if err != nil {
			return fmt.Errorf("search: find %q: %w", d.Name, err)
		}
		if !found {
			continue
		}
		summary := truncate(d.Summary, maxSummaryLen)
		keywords := truncate(d.Keywords, maxKeywordsLen)
		if _, err := tx.Exec(`UPDATE packages_meta SET summary = ?, keywords = ?, details_at = ? WHERE id = ?`, summary, keywords, now.Unix(), r.id); err != nil {
			return fmt.Errorf("search: update details %q: %w", d.Name, err)
		}
		if r.summary != summary || r.keywords != keywords {
			if err := setFTSText(tx, r, summary, keywords); err != nil {
				return fmt.Errorf("search: %w", err)
			}
		}
	}

	return tx.Commit()
}

// StaleDetails returns, most downloaded first, the names among the limit most
// downloaded packages whose summary and keywords were never read from PyPI or
// were read at or before olderThan, to the second.
func (idx *Index) StaleDetails(limit int, olderThan time.Time) ([]string, error) {
	rows, err := idx.db.Query(`
		SELECT name FROM (
			SELECT name, details_at FROM packages_meta
			WHERE downloads > 0
			ORDER BY downloads DESC
			LIMIT ?
		) WHERE details_at <= ?
	`, limit, olderThan.Unix())
	if err != nil {
		return nil, fmt.Errorf("search: stale details: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("search: stale details scan: %w", err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: stale details rows: %w", err)
	}
	return names, nil
}

// NameSet collects the normalized names of one listing as 64-bit hashes, about
// 8 MB for a million names. A hash collision can only make PruneAbsent keep a
// name it should have removed, never remove one it should have kept.
type NameSet struct {
	hashes []uint64
	sorted bool
}

// nameHash is FNV-1a over a normalized name.
func nameHash(norm string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(norm); i++ {
		h ^= uint64(norm[i])
		h *= 1099511628211
	}
	return h
}

// Add records name, spelled as the listing spells it.
func (s *NameSet) Add(name string) {
	s.hashes = append(s.hashes, nameHash(NormalizeName(name)))
	s.sorted = false
}

// Len returns the number of names added.
func (s *NameSet) Len() int { return len(s.hashes) }

func (s *NameSet) has(norm string) bool {
	if !s.sorted {
		slices.Sort(s.hashes)
		s.sorted = true
	}
	_, ok := slices.BinarySearch(s.hashes, nameHash(norm))
	return ok
}

// PruneAbsent deletes the packages whose names are not in listing, the
// complete set PyPI's simple index returned, and returns how many it deleted.
// It deletes nothing, and returns ErrListingTooSmall or ErrPruneTooLarge, when
// the listing covers under 90% of the index or the removal would take more
// than 10% of it: either means the listing was partial or wrong, not that
// that many projects left PyPI.
func (idx *Index) PruneAbsent(ctx context.Context, listing *NameSet) (int, error) {
	existing, err := idx.Count()
	if err != nil {
		return 0, err
	}
	if existing == 0 {
		return 0, nil
	}
	if float64(listing.Len()) < pruneMinListing*float64(existing) {
		return 0, fmt.Errorf("%w: listing has %d names, index has %d", ErrListingTooSmall, listing.Len(), existing)
	}
	maxPrune := max(int(pruneMaxFraction*float64(existing)), pruneMinCap)

	rows, err := idx.db.QueryContext(ctx, `SELECT id, name_norm FROM packages_meta`)
	if err != nil {
		return 0, fmt.Errorf("search: scan for prune: %w", err)
	}
	var stale []int64
	for rows.Next() {
		var id int64
		var norm string
		if err := rows.Scan(&id, &norm); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("search: scan for prune: %w", err)
		}
		if !listing.has(norm) {
			stale = append(stale, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("search: scan for prune: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("search: scan for prune: %w", err)
	}
	if len(stale) > maxPrune {
		return 0, fmt.Errorf("%w: %d of %d names are absent", ErrPruneTooLarge, len(stale), existing)
	}

	for start := 0; start < len(stale); start += pruneBatch {
		batch := stale[start:min(start+pruneBatch, len(stale))]
		if err := idx.deleteIDs(ctx, batch); err != nil {
			return start, err
		}
	}
	return len(stale), nil
}

func (idx *Index) deleteIDs(ctx context.Context, ids []int64) error {
	tx, err := idx.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("search: begin prune tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	for _, id := range ids {
		for _, q := range []string{
			`DELETE FROM packages_fts WHERE rowid = ?`,
			`DELETE FROM popular_fts WHERE rowid = ?`,
			`DELETE FROM packages_meta WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return fmt.Errorf("search: prune %d: %w", id, err)
			}
		}
	}
	return tx.Commit()
}

const lookupSQL = `SELECT name, summary, downloads FROM packages_meta WHERE name_norm = ?`

// Lookup returns the indexed entry whose PEP 503 normalized name equals that of
// name, so "Flask", "flask" and "typing_extensions" find their packages.
// Returns ok=false when the package is not in the index (no error).
func (idx *Index) Lookup(ctx context.Context, name string) (PackageEntry, bool, error) {
	row := idx.db.QueryRowContext(ctx, lookupSQL, NormalizeName(name))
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

// CheckReady verifies that the search database accepts a write and returns it
// on read, and returns the number of indexed packages. It waits at most 2
// seconds for a lock, so that a busy database answers the readiness probe as
// unready instead of holding it for the DSN's 5.
func (idx *Index) CheckReady(ctx context.Context) (int64, error) {
	conn, err := idx.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	restore, err := sqlitedsn.BorrowBusyTimeout(ctx, conn, 2*time.Second)
	if err != nil {
		return 0, err
	}
	defer restore()
	if _, err := conn.ExecContext(ctx, `INSERT INTO index_state (key, value) VALUES ('readiness', '1') ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)`); err != nil {
		return 0, err
	}
	var value string
	if err := conn.QueryRowContext(ctx, `SELECT value FROM index_state WHERE key = 'readiness'`).Scan(&value); err != nil {
		return 0, err
	}
	var count int64
	err = conn.QueryRowContext(ctx, `SELECT count(*) FROM packages_meta`).Scan(&count)
	return count, err
}

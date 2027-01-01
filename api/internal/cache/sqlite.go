package cache

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/pypx/api/internal/sqlitedsn"
	_ "modernc.org/sqlite"
)

// Cacher is the interface that both Cache and MemoryCache implement.
type Cacher interface {
	Get(key string, ttl time.Duration) (data []byte, fresh bool, err error)
	Set(key string, value []byte, ttl time.Duration) error
	Delete(key string) error
	Close() error
}

// Cache is a SQLite-backed key/value cache with TTL-based freshness.
type Cache struct {
	db *sql.DB
	// path is the database file, or empty for an in-memory database.
	path string
}

// New opens (or creates) a SQLite database at dsn and initialises the cache
// table. Use ":memory:" for an ephemeral in-process cache.
func New(dsn string) (*Cache, error) {
	db, err := sql.Open("sqlite", sqlitedsn.WithConnectionPragmas(dsn))
	if err != nil {
		return nil, err
	}

	if dsn == ":memory:" {
		// Each connection to ":memory:" opens its own empty database, so the
		// pool must hold exactly one, and it must never be recycled.
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(5 * time.Minute)
	}

	if err := createCacheTable(db, dsn); err != nil {
		_ = db.Close()
		return nil, err
	}

	// created_at serves Sweep's age cut-off. accessed_at is set only for key
	// families whose retention counts from the last read (see retention).
	if err = migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	// readiness holds the one row that CheckReady writes.
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS readiness (id INTEGER PRIMARY KEY, ticks INTEGER NOT NULL)`); err != nil {
		_ = db.Close()
		return nil, err
	}

	c := &Cache{db: db}
	if dsn != ":memory:" && !strings.HasPrefix(dsn, "file:") {
		c.path = dsn
	}
	return c, nil
}

func createCacheTable(db *sql.DB, dsn string) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if !strings.HasPrefix(dsn, "file:") {
		var pages int
		if err := conn.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
			return err
		}
		// WAL writes the first page, so set auto_vacuum before enabling WAL
		// or creating any tables. Sweep still converts legacy files.
		if pages == 0 {
			if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL`); err != nil {
				return err
			}
		}
		if dsn != ":memory:" {
			if _, err := conn.ExecContext(ctx, `PRAGMA journal_mode=WAL`); err != nil {
				return err
			}
		}
	}

	_, err = conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS cache (
			key        TEXT    PRIMARY KEY,
			value      BLOB    NOT NULL,
			created_at INTEGER NOT NULL
		)
	`)
	return err
}

// migrate adds what newer code needs to a cache database made by older code.
func migrate(db *sql.DB) error {
	var hasAccessed int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('cache') WHERE name = 'accessed_at'`).Scan(&hasAccessed); err != nil {
		return err
	}
	if hasAccessed == 0 {
		if _, err := db.Exec(`ALTER TABLE cache ADD COLUMN accessed_at INTEGER`); err != nil {
			return err
		}
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_cache_created_at ON cache(created_at)`)
	return err
}

// Set stores value under key with the current timestamp. Any existing entry for the same key is replaced.
// The ttl parameter is accepted for interface compatibility but ignored; TTL is enforced
// only during Get calls. A large value is stored compressed: see compressThreshold.
func (c *Cache) Set(key string, value []byte, _ time.Duration) error {
	row, err := encodeRow(value)
	if err != nil {
		return err
	}
	_, err = c.db.Exec(
		`INSERT OR REPLACE INTO cache (key, value, created_at) VALUES (?, ?, ?)`,
		key, row, time.Now().Unix(),
	)
	if err != nil {
		logSetFailure(key, err)
	}
	return err
}

// setFailureLogInterval spaces the log lines for one key family. Handlers
// ignore the error Set returns, so this line is the only sign that a database
// is dropping writes; a database that is locked or full fails every Set, and a
// line each would flood the log.
const setFailureLogInterval = time.Minute

var setFailureLog struct {
	sync.Mutex
	last map[string]time.Time
}

// logSetFailure logs a failed Set, at most once per interval for each key
// family (the part of the key before the first colon).
func logSetFailure(key string, err error) {
	family := key
	if i := strings.IndexByte(key, ':'); i >= 0 {
		family = key[:i]
	}

	setFailureLog.Lock()
	defer setFailureLog.Unlock()
	if setFailureLog.last == nil {
		setFailureLog.last = make(map[string]time.Time)
	}
	if time.Since(setFailureLog.last[family]) < setFailureLogInterval {
		return
	}
	setFailureLog.last[family] = time.Now()
	log.Printf("cache: set %q failed (logged once a minute per %q family): %v", key, family, err)
}

// getWithTime retrieves the value stored under key along with its original
// created_at timestamp in a single atomic row scan. A zero createdAt means
// the key was not found.
func (c *Cache) getWithTime(key string, ttl time.Duration) (data []byte, fresh bool, createdAt time.Time, err error) {
	var value []byte
	var tsUnix int64

	row := c.db.QueryRow(
		`SELECT value, created_at FROM cache WHERE key = ?`, key,
	)
	if err = row.Scan(&value, &tsUnix); err != nil {
		if err == sql.ErrNoRows {
			return nil, false, time.Time{}, nil
		}
		return nil, false, time.Time{}, err
	}

	value, err = decodeRow(value)
	if err != nil {
		// A miss, so the caller builds the value again and replaces the row.
		log.Printf("cache: ignoring unreadable row %s: %v", key, err)
		return nil, false, time.Time{}, nil
	}
	if readTracked(key) {
		c.touch(key)
	}
	t := time.Unix(tsUnix, 0)
	age := time.Since(t)
	return value, age < ttl, t, nil
}

// Get retrieves the value stored under key.
//
// If the key does not exist, data is nil and err is nil.
// If the key exists but is older than ttl, data is returned with fresh=false
// (stale-while-revalidate: the caller can serve the stale data and refresh in
// the background).
// If the key exists and is within ttl, fresh=true.
func (c *Cache) Get(key string, ttl time.Duration) (data []byte, fresh bool, err error) {
	data, fresh, _, err = c.getWithTime(key, ttl)
	return
}

// Delete removes a single cache entry. Missing keys are not an error.
func (c *Cache) Delete(key string) error {
	_, err := c.db.Exec(`DELETE FROM cache WHERE key = ?`, key)
	return err
}

// A docs row holds hundreds of kilobytes, and deleting one reads every page of
// it: the v1.5.5 deploy purged 11,744 in 3m49s, about 20 ms a row, while a
// delete holds the database's one write lock until it commits. So the purge
// deletes purgeBatch rows per write, then leaves the lock free for as long as
// the write held it, and never less than purgeMinPause. SQLite's busy handler
// polls for the lock, at most 100 ms apart, instead of queueing for it, so a
// writer waiting behind back-to-back batches could miss every gap until its
// busy timeout ran out: 2 seconds for the readiness check.
const (
	purgeBatch    = 16
	purgeMinPause = 150 * time.Millisecond
)

// purgePause waits between two batches of PurgeDocsBefore. Tests replace it to
// look at the database while the purge is part way through.
var purgePause = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// PurgeDocsBefore deletes cached docs, docs errors and diffs written under any
// extractor version other than the given one, a few rows at a time (see
// purgeBatch), and returns how many it deleted, also when ctx ends first. Keys
// of other families are kept.
func (c *Cache) PurgeDocsBefore(ctx context.Context, version int) (int64, error) {
	var total int64
	for _, family := range []string{"docs", "docs-err", "diff", "diffjson"} {
		first, current := family+":", fmt.Sprintf("%s:v%d:", family, version)
		// The family's keys sort from first up to, not including, prefixEnd(first),
		// with the current version's in the middle. Ranges let each batch find its
		// rows in the key's index instead of reading the whole table.
		for _, r := range [][2]string{{first, current}, {prefixEnd(current), prefixEnd(first)}} {
			n, err := c.deleteKeyRange(ctx, r[0], r[1])
			total += n
			if err != nil {
				return total, err
			}
		}
	}
	return total, nil
}

// prefixEnd returns the least key above every key that starts with prefix,
// whose last byte must not be 0xff: the prefixes here end in ':', and ';'
// follows it.
func prefixEnd(prefix string) string {
	return prefix[:len(prefix)-1] + string(prefix[len(prefix)-1]+1)
}

// deleteKeyRange deletes the rows whose keys are at least from and below to,
// purgeBatch at a time.
func (c *Cache) deleteKeyRange(ctx context.Context, from, to string) (int64, error) {
	var total int64
	for {
		start := time.Now()
		res, err := c.db.ExecContext(ctx,
			`DELETE FROM cache WHERE rowid IN (SELECT rowid FROM cache WHERE key >= ? AND key < ? LIMIT ?)`,
			from, to, purgeBatch,
		)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < purgeBatch {
			return total, nil
		}
		if err := purgePause(ctx, max(time.Since(start), purgeMinPause)); err != nil {
			return total, err
		}
	}
}

// Close releases the underlying database connection.
func (c *Cache) Close() error {
	return c.db.Close()
}

// ListPackageNames returns the name of every package with a package page row,
// i.e. every package that has been fetched and cached at least once. A page key
// is "pkg:{name}", or "pkg:{source}:{name}" for a release-source rollout mode
// (pkg:simple:requests). A normalized name has no colon, so the name is what
// follows the last one, and a package cached under several modes is listed once.
func (c *Cache) ListPackageNames() ([]string, error) {
	rows, err := c.db.Query(`SELECT key FROM cache WHERE key LIKE 'pkg:%'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var names []string
	seen := make(map[string]bool)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		name := key[strings.LastIndexByte(key, ':')+1:]
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names, rows.Err()
}

// CheckReady verifies that the cache database accepts a write and returns it
// on read. It waits at most 2 seconds for a lock, so that a busy database
// answers the readiness probe as unready instead of holding it for the DSN's 5.
func (c *Cache) CheckReady(ctx context.Context) error {
	conn, err := c.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	restore, err := sqlitedsn.BorrowBusyTimeout(ctx, conn, 2*time.Second)
	if err != nil {
		return err
	}
	defer restore()
	if _, err := conn.ExecContext(ctx, `INSERT INTO readiness (id, ticks) VALUES (1, 1) ON CONFLICT(id) DO UPDATE SET ticks = ticks + 1`); err != nil {
		return err
	}
	var ticks int64
	return conn.QueryRowContext(ctx, `SELECT ticks FROM readiness WHERE id = 1`).Scan(&ticks)
}

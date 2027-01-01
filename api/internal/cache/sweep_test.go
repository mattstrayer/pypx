package cache

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/pypx/api/internal/sqlitedsn"
	"modernc.org/sqlite"
)

// sweepNow is the clock the sweep tests run at. Row ages are offsets from it.
var sweepNow = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

type seedRow struct {
	key      string
	age      time.Duration // since the row was written
	readAge  time.Duration // since the row was last read; zero means never read
	wantKeep bool
}

func newFileCache(t *testing.T) (*Cache, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pypx.db")
	c, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, path
}

func insertRow(t *testing.T, db *sql.DB, key string, value []byte, age, readAge time.Duration) {
	t.Helper()
	created := sweepNow.Add(-age).Unix()
	var accessed any
	if readAge > 0 {
		accessed = sweepNow.Add(-readAge).Unix()
	}
	if _, err := db.Exec(`INSERT INTO cache (key, value, created_at, accessed_at) VALUES (?, ?, ?, ?)`, key, value, created, accessed); err != nil {
		t.Fatalf("insert %s: %v", key, err)
	}
}

func keysOf(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT key FROM cache ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

// TestSweepDeletesOnlyRowsPastRetention: rows well past each family's TTL go,
// docs-err after a day and diff rows not read in 30 days; fresh rows, rows
// still being read and families without an expiry stay.
func TestSweepDeletesOnlyRowsPastRetention(t *testing.T) {
	c, _ := newFileCache(t)
	const (
		h = time.Hour
		d = 24 * time.Hour
	)
	rows := []seedRow{
		{key: "pkg:requests", age: 2 * h, wantKeep: true},
		{key: "pkg:left-pad-2", age: 45 * d},
		{key: "raw:flask", age: 31 * d},
		{key: "raw:django", age: 29 * d, wantKeep: true},
		{key: "stats:numpy:3m", age: 40 * d},
		{key: "security:ecdsa", age: 31 * d},
		{key: "extras:pytest", age: 31 * d},
		{key: "changelog:rich", age: 31 * d},
		{key: "docs-latest:requests", age: 40 * d},
		{key: "docs-err:v12:numpy:2.1.0", age: 25 * h},
		{key: "docs-err:v12:numpy:2.0.0", age: 2 * h, wantKeep: true},
		{key: "docs:v12:requests:2.32.3", age: 400 * d, wantKeep: true},
		{key: "diff:v12:requests:2.31.0:2.32.3", age: 90 * d, readAge: 2 * d, wantKeep: true},
		{key: "diff:v12:requests:2.30.0:2.31.0", age: 90 * d},
		{key: "diff:v12:requests:2.29.0:2.30.0", age: 90 * d, readAge: 40 * d},
		{key: "diff:v12:flask:3.0.0:3.1.0", age: 5 * d, wantKeep: true},
		{key: "diffjson:v12:requests:2.30.0:2.31.0", age: 90 * d},
		{key: "diffjson:v12:requests:2.31.0:2.32.3", age: 90 * d, readAge: 3 * d, wantKeep: true},
		{key: "typed:requests:2.32.3", age: 100 * d},
		{key: "typed:requests:2.33.0", age: 10 * d, wantKeep: true},
		{key: "popular:12", age: 100 * d, wantKeep: true},
	}
	var wantKeys []string
	for _, r := range rows {
		insertRow(t, c.db, r.key, []byte(`{"cached":true}`), r.age, r.readAge)
		if r.wantKeep {
			wantKeys = append(wantKeys, r.key)
		}
	}
	sort.Strings(wantKeys)

	res, err := c.Sweep(context.Background(), sweepNow)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if got := keysOf(t, c.db); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("surviving keys\n got: %v\nwant: %v", got, wantKeys)
	}
	wantDeleted := map[string]int64{
		"docs-err:": 1, "diff:": 2, "diffjson:": 1, "raw:": 1, "pkg:": 1,
		"stats:": 1, "security:": 1, "extras:": 1, "changelog:": 1, "docs-latest:": 1, "typed:": 1,
	}
	for prefix, n := range res.Deleted {
		if n == 0 {
			delete(res.Deleted, prefix)
		}
	}
	if !reflect.DeepEqual(res.Deleted, wantDeleted) {
		t.Errorf("deleted per family\n got: %v\nwant: %v", res.Deleted, wantDeleted)
	}
}

// TestSweepBatchesLargeDeletes covers a backlog bigger than one DELETE batch,
// which is what the first sweep on a database that never swept looks like.
func TestSweepBatchesLargeDeletes(t *testing.T) {
	c, _ := newFileCache(t)
	for i := 0; i < sweepBatch*3+17; i++ {
		insertRow(t, c.db, fmt.Sprintf("docs-err:v12:pkg%d:1.0", i), []byte("boom"), 48*time.Hour, 0)
	}
	insertRow(t, c.db, "docs-err:v12:requests:2.32.3", []byte("boom"), time.Hour, 0)

	res, err := c.Sweep(context.Background(), sweepNow)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if want := int64(sweepBatch*3 + 17); res.Deleted["docs-err:"] != want {
		t.Errorf("deleted docs-err rows = %d, want %d", res.Deleted["docs-err:"], want)
	}
	if got := keysOf(t, c.db); !reflect.DeepEqual(got, []string{"docs-err:v12:requests:2.32.3"}) {
		t.Errorf("surviving keys = %v", got)
	}
}

// TestSweepReturnsFreedSpaceToDisk covers incremental vacuum on a database that
// New created: deleting rows must shrink the file, not just free pages inside it.
func TestSweepReturnsFreedSpaceToDisk(t *testing.T) {
	c, path := newFileCache(t)
	fillStale(t, c.db, 120)

	res, err := c.Sweep(context.Background(), sweepNow)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if res.Converted {
		t.Error("a database created by New must not need the one-time VACUUM")
	}
	assertShrunk(t, path, res)
}

// TestSweepConvertsDatabaseFromBeforeIncrementalVacuum covers the production
// file: created by earlier code without auto_vacuum, without accessed_at and
// without the created_at index. Opening it must migrate, and the first sweep
// must rewrite it once so later sweeps can vacuum incrementally.
func TestSweepConvertsDatabaseFromBeforeIncrementalVacuum(t *testing.T) {
	c, path := newLegacyCache(t)

	var accessed, indexed int
	if err := c.db.QueryRow(`SELECT count(*) FROM pragma_table_info('cache') WHERE name = 'accessed_at'`).Scan(&accessed); err != nil {
		t.Fatal(err)
	}
	if err := c.db.QueryRow(`SELECT count(*) FROM pragma_index_list('cache') WHERE name = 'idx_cache_created_at'`).Scan(&indexed); err != nil {
		t.Fatal(err)
	}
	if accessed != 1 || indexed != 1 {
		t.Fatalf("migration left accessed_at=%d idx_cache_created_at=%d, want 1 and 1", accessed, indexed)
	}

	res, err := c.Sweep(context.Background(), sweepNow)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if !res.Converted {
		t.Fatal("first sweep did not convert the legacy database")
	}
	assertShrunk(t, path, res)

	var mode int
	if err := c.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != 2 {
		t.Errorf("auto_vacuum = %d after the first sweep, want 2 (incremental)", mode)
	}
	if got := keysOf(t, c.db); !reflect.DeepEqual(got, []string{"pkg:requests"}) {
		t.Errorf("surviving keys = %v, want only pkg:requests", got)
	}
	res, err = c.Sweep(context.Background(), sweepNow)
	if err != nil || res.Converted {
		t.Errorf("second sweep: converted=%t err=%v, want no conversion", res.Converted, err)
	}
}

// TestGetRecordsReadsOfDiffRows covers the 30-day unread rule: a diff row that
// the API serves must count as read, or the sweep deletes pages people use.
func TestGetRecordsReadsOfDiffRows(t *testing.T) {
	c, _ := newFileCache(t)
	key := "diff:v12:requests:2.31.0:2.32.3"
	if err := c.Set(key, []byte("--- 2.31.0\n+++ 2.32.3\n"), 0); err != nil {
		t.Fatal(err)
	}
	// Written 90 days ago and never read since.
	old := time.Now().Add(-90 * 24 * time.Hour).Unix()
	if _, err := c.db.Exec(`UPDATE cache SET created_at = ?`, old); err != nil {
		t.Fatal(err)
	}

	if _, _, err := c.Get(key, 0); err != nil {
		t.Fatal(err)
	}
	res, err := c.Sweep(context.Background(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Total() != 0 {
		t.Errorf("sweep deleted a diff row read just now: %v", res)
	}

	if _, err := c.db.Exec(`UPDATE cache SET accessed_at = ?`, time.Now().Add(-40*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	res, err = c.Sweep(context.Background(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["diff:"] != 1 {
		t.Errorf("sweep kept a diff row unread for 40 days: %v", res)
	}
}

// newLegacyCache opens a file written by code from before incremental
// auto-vacuum: no auto_vacuum, no accessed_at, no created_at index, and about
// 6 MB of rows that the sweep will delete.
func newLegacyCache(t *testing.T) (*Cache, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pypx.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE cache (key TEXT PRIMARY KEY, value BLOB NOT NULL, created_at INTEGER NOT NULL)`,
	} {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	fillStaleLegacy(t, old, 120)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	c, err := New(path)
	if err != nil {
		t.Fatalf("New on a legacy database: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, path
}

// TestSweepConvertsOnlyWithHeadroom: the one-time VACUUM needs twice the file
// in free space on the volume (2.01 times measured at its peak) plus
// vacuumHeadroom. One byte short, or a volume whose free space is unknown, and
// the sweep must leave the file unrewritten, with its free pages still in it.
func TestSweepConvertsOnlyWithHeadroom(t *testing.T) {
	tests := []struct {
		name        string
		spare       int64 // free space beyond twice the file size plus vacuumHeadroom
		unknown     bool
		wantConvert bool
	}{
		{name: "one byte short", spare: -1},
		{name: "free space unknown", unknown: true},
		{name: "exactly enough", spare: 0, wantConvert: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, path := newLegacyCache(t)
			orig := volumeFree
			t.Cleanup(func() { volumeFree = orig })
			volumeFree = func(p string) (int64, bool) {
				if tt.unknown {
					return 0, false
				}
				fi, err := os.Stat(p)
				if err != nil {
					t.Error(err)
					return 0, false
				}
				return 2*fi.Size() + vacuumHeadroom + tt.spare, true
			}

			res, err := c.Sweep(context.Background(), sweepNow)
			if err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			if res.Converted != tt.wantConvert {
				t.Fatalf("converted = %t, want %t (%v)", res.Converted, tt.wantConvert, res)
			}
			var mode, freePages int
			if err := c.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil {
				t.Fatal(err)
			}
			if err := c.db.QueryRow(`PRAGMA freelist_count`).Scan(&freePages); err != nil {
				t.Fatal(err)
			}
			if tt.wantConvert {
				assertShrunk(t, path, res)
				if mode != 2 {
					t.Errorf("auto_vacuum = %d after converting, want 2", mode)
				}
				return
			}
			if mode != 0 || freePages == 0 {
				t.Errorf("auto_vacuum = %d, free pages = %d; want the file as it was: 0 and the deleted rows' pages", mode, freePages)
			}
			if res.BytesAfter < 5<<20 {
				t.Errorf("file shrank to %d bytes without the headroom to rewrite it", res.BytesAfter)
			}
		})
	}
}

func fillStale(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	insertRow(t, db, "pkg:requests", []byte(`{"name":"requests"}`), time.Hour, 0)
	for i := 0; i < n; i++ {
		insertRow(t, db, fmt.Sprintf("raw:pkg%d", i), randomBytes(t, 50<<10), 60*24*time.Hour, 0)
	}
}

func fillStaleLegacy(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	add := func(key string, value []byte, age time.Duration) {
		if _, err := db.Exec(`INSERT INTO cache (key, value, created_at) VALUES (?, ?, ?)`, key, value, sweepNow.Add(-age).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	add("pkg:requests", []byte(`{"name":"requests"}`), time.Hour)
	for i := 0; i < n; i++ {
		add(fmt.Sprintf("raw:pkg%d", i), randomBytes(t, 50<<10), 60*24*time.Hour)
	}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func assertShrunk(t *testing.T, path string, res SweepResult) {
	t.Helper()
	t.Log(res)
	if res.BytesBefore < 5<<20 {
		t.Fatalf("fixture too small to show shrinking: %d bytes", res.BytesBefore)
	}
	if res.BytesAfter > 1<<20 {
		t.Errorf("file is %d bytes after the sweep, want under 1 MiB (was %d)", res.BytesAfter, res.BytesBefore)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() != res.BytesAfter {
		t.Errorf("file size on disk = %v, %v; result says %d", fi, err, res.BytesAfter)
	}
}

// busyTimeoutOf reads the busy timeout of whichever connection the pool hands
// out; with one connection in the pool that is the one the code under test used.
func busyTimeoutOf(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var ms int64
	if err := conn.QueryRowContext(context.Background(), `PRAGMA busy_timeout`).Scan(&ms); err != nil {
		t.Fatal(err)
	}
	return ms
}

// The readiness check borrows 2 seconds and the sweep 30; the connection must
// return to the pool with the DSN's 5000 ms, or every later query that uses it
// waits for the borrowed time when the database is locked.
func TestReadinessCheckAndSweepLeaveThePoolWithTheDSNBusyTimeout(t *testing.T) {
	c, _ := newFileCache(t)
	c.db.SetMaxOpenConns(1)
	ctx := context.Background()

	if err := c.CheckReady(ctx); err != nil {
		t.Fatalf("CheckReady: %v", err)
	}
	if got := busyTimeoutOf(t, c.db); got != 5000 {
		t.Errorf("busy_timeout after CheckReady = %d ms, want 5000", got)
	}

	if _, err := c.Sweep(ctx, sweepNow); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if got := busyTimeoutOf(t, c.db); got != 5000 {
		t.Errorf("busy_timeout after Sweep = %d ms, want 5000", got)
	}
}

// The readiness check waits 2 seconds for the cache's write lock, so the sweep
// must not hold it while it looks for expired rows: that scan reads nearly the
// whole table for docs-err:. Another connection holds the lock throughout.
func TestSweepFindsExpiredRowsWhileAnotherWriterHoldsTheLock(t *testing.T) {
	c, _ := newFileCache(t)
	insertRow(t, c.db, "docs-err:v12:requests:2.32.3", []byte("boom"), 48*time.Hour, 0)
	insertRow(t, c.db, "docs-err:v12:numpy:2.2.0", []byte("boom"), time.Hour, 0)
	var want int64
	if err := c.db.QueryRow(`SELECT rowid FROM cache WHERE key = 'docs-err:v12:requests:2.32.3'`).Scan(&want); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	c.db.SetMaxIdleConns(0) // Force a new physical connection for the scan.
	holder, err := c.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	if _, err := holder.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = holder.ExecContext(context.Background(), `ROLLBACK`) }()

	start := time.Now()
	scanner, err := c.db.Conn(ctx)
	if err != nil {
		t.Fatalf("open scanner connection with a writer active after %s: %v", time.Since(start).Round(time.Millisecond), err)
	}
	defer func() { _ = scanner.Close() }()
	ids, err := expiredRows(ctx, scanner, retention[0], sweepNow.Add(-day).Unix())
	if err != nil {
		t.Fatalf("scan for expired %s rows while another connection writes: %v", retention[0].prefix, err)
	}
	if !reflect.DeepEqual(ids, []int64{want}) {
		t.Errorf("expired rowids = %v, want [%d]", ids, want)
	}
}

// Each sweep write must be followed by a pause with the write lock released,
// or a cache write waiting on the lock never gets it: SQLite's busy handler
// retries at most every 100 ms, and a write issued at once wins the lock
// first. The pause here writes from another connection that does not wait.
func TestSweepPausesWithTheLockReleasedAfterEachWrite(t *testing.T) {
	c, path := newFileCache(t)
	c.db.SetMaxOpenConns(1)
	fillStale(t, c.db, 2*sweepBatch+17)

	var commits int
	conn, err := c.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Raw(func(dc any) error {
		dc.(sqlite.HookRegisterer).RegisterCommitHook(func() int32 { commits++; return 0 })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	other, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()

	var pauses int
	orig := pauseAfterWrite
	t.Cleanup(func() { pauseAfterWrite = orig })
	pauseAfterWrite = func(context.Context) error {
		pauses++
		if commits != pauses {
			t.Errorf("pause %d came after %d sweep commits, want one commit per pause", pauses, commits)
			commits = pauses
		}
		if _, err := other.Exec(`INSERT INTO readiness (id, ticks) VALUES (1, 1) ON CONFLICT(id) DO UPDATE SET ticks = ticks + 1`); err != nil {
			t.Errorf("write from another connection at pause %d: %v", pauses, err)
		}
		return nil
	}

	res, err := c.Sweep(context.Background(), sweepNow)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if res.Deleted["raw:"] != 2*sweepBatch+17 {
		t.Fatalf("deleted raw rows = %d, want %d", res.Deleted["raw:"], 2*sweepBatch+17)
	}
	// Three DELETE batches, then the incremental vacuum of 417 rows of 50 KiB,
	// about 5,000 pages and so more than one step.
	if pauses < 3+2 {
		t.Errorf("sweep paused %d times, want at least 3 after its deletes and 2 in its incremental vacuum", pauses)
	}
	assertShrunk(t, path, res)
}

// The closing checkpoint holds the write lock while it waits for readers, so
// behind a reader that stays open it must give up within the readiness check's
// 2 seconds instead of keeping the sweep's 30.
func TestSweepCheckpointGivesUpBehindAnOpenReader(t *testing.T) {
	c, _ := newFileCache(t)
	insertRow(t, c.db, "pkg:requests", []byte(`{"name":"requests"}`), time.Hour, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sweeper, err := c.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sweeper.Close() }()
	restore, err := sqlitedsn.BorrowBusyTimeout(ctx, sweeper, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer restore()

	reader, err := c.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if _, err := reader.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = reader.ExecContext(context.Background(), `ROLLBACK`) }()
	var n int
	if err := reader.QueryRowContext(ctx, `SELECT count(*) FROM cache`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	insertRow(t, c.db, "pkg:numpy", []byte(`{"name":"numpy"}`), time.Hour, 0)

	start := time.Now()
	busy, err := checkpoint(ctx, sweeper)
	if err != nil {
		t.Fatalf("checkpoint behind an open reader: %v after %s", err, time.Since(start).Round(time.Millisecond))
	}
	if !busy {
		t.Error("checkpoint reported done while a reader still held an older snapshot")
	}
	if waited := time.Since(start); waited >= 2*time.Second {
		t.Errorf("checkpoint waited %s for the reader, want under the readiness check's 2s", waited.Round(time.Millisecond))
	}
}

package cache

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/pypx/api/internal/sqlitedsn"
)

const day = 24 * time.Hour

// retentionRule deletes rows of one key family once they are older than maxAge.
type retentionRule struct {
	prefix string
	maxAge time.Duration
	// byRead counts the age from the last read as well as the last write, so a
	// row someone still reads survives. Reads are recorded in accessed_at for
	// these families only.
	byRead bool
}

// retention lists the families that Sweep trims. Ages are several times the
// family's TTL, so a row that a request would still refresh or serve as a stale
// fallback is not touched. Docs rows are absent on purpose: they never expire,
// are keyed by version and are costly to extract again. PurgeDocsBefore drops
// those of an old extractor version.
var retention = []retentionRule{
	{prefix: "docs-err:", maxAge: day},
	{prefix: "diff:", maxAge: 30 * day, byRead: true},
	{prefix: "diffjson:", maxAge: 30 * day, byRead: true},
	{prefix: "raw:", maxAge: 30 * day},
	{prefix: "simple:", maxAge: 30 * day},
	{prefix: "pkg:", maxAge: 30 * day},
	{prefix: "stats:", maxAge: 30 * day},
	{prefix: "security:", maxAge: 30 * day},
	{prefix: "extras:", maxAge: 30 * day},
	{prefix: "changelog:", maxAge: 30 * day},
	{prefix: "docs-latest:", maxAge: 30 * day},
	{prefix: "typed:", maxAge: 90 * day},
}

const (
	// sweepBatch bounds one DELETE so the write lock is released between
	// batches and request handlers can write to the cache.
	sweepBatch = 200
	// vacuumPages is the number of pages one incremental_vacuum call frees.
	vacuumPages = 2000
	// touchEvery limits recording reads to one write per row per day.
	touchEvery = day
)

// SweepResult reports what one Sweep removed.
type SweepResult struct {
	// Deleted counts the rows removed per key prefix.
	Deleted map[string]int64
	// Converted is set when the database was rewritten once to enable
	// incremental auto-vacuum.
	Converted bool
	// BytesBefore and BytesAfter are the database file sizes around the sweep.
	BytesBefore, BytesAfter int64
}

// Total returns the number of rows removed.
func (r SweepResult) Total() int64 {
	var n int64
	for _, v := range r.Deleted {
		n += v
	}
	return n
}

func (r SweepResult) String() string {
	var parts []string
	for _, rule := range retention {
		if n := r.Deleted[rule.prefix]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s%d", rule.prefix, n))
		}
	}
	return fmt.Sprintf("deleted %d rows [%s], converted=%t, file %d -> %d bytes",
		r.Total(), strings.Join(parts, " "), r.Converted, r.BytesBefore, r.BytesAfter)
}

// readTracked reports whether a family's retention counts from the last read.
func readTracked(key string) bool {
	for _, rule := range retention {
		if rule.byRead && strings.HasPrefix(key, rule.prefix) {
			return true
		}
	}
	return false
}

// touch records a read of key, at most once per touchEvery. A failure is
// logged and ignored: it only makes the row age out sooner.
func (c *Cache) touch(key string) {
	now := time.Now().Unix()
	_, err := c.db.Exec(
		`UPDATE cache SET accessed_at = ? WHERE key = ? AND (accessed_at IS NULL OR accessed_at < ?)`,
		now, key, now-int64(touchEvery/time.Second),
	)
	if err != nil {
		log.Printf("cache: record read of %s: %v", key, err)
	}
}

// Sweep deletes rows past their family's retention (see retention), then
// returns the freed pages to the filesystem. Memory-cache hits never reach
// SQLite, so a row served only from memory ages out and is built again once.
//
// A database created before incremental auto-vacuum existed is rewritten once
// with VACUUM, which blocks cache writes while it runs. VACUUM builds a copy in
// SQLite's temporary directory and then writes it back through the write-ahead
// log, so it needs about twice the file size free on the data volume only when
// SQLITE_TMPDIR names that volume, as the compose files set it (see
// vacuumPeak). Sweep skips the conversion and reports the reason when the space
// is missing.
func (c *Cache) Sweep(ctx context.Context, now time.Time) (SweepResult, error) {
	res := SweepResult{Deleted: map[string]int64{}}
	res.BytesBefore = c.fileSize()

	// Deleting a batch can wait behind a long write, longer than the DSN's 5
	// seconds, so the sweep runs on one connection that waits for 30.
	conn, err := c.db.Conn(ctx)
	if err != nil {
		return res, err
	}
	defer func() { _ = conn.Close() }()
	restore, err := sqlitedsn.BorrowBusyTimeout(ctx, conn, 30*time.Second)
	if err != nil {
		return res, err
	}
	defer restore()

	for _, rule := range retention {
		cutoff := now.Add(-rule.maxAge).Unix()
		query := `DELETE FROM cache WHERE rowid IN (
			SELECT rowid FROM cache WHERE created_at < ? AND substr(key, 1, ?) = ?`
		args := []any{cutoff, len(rule.prefix), rule.prefix}
		if rule.byRead {
			query += ` AND COALESCE(accessed_at, created_at) < ?`
			args = append(args, cutoff)
		}
		query += ` LIMIT ?)`
		args = append(args, sweepBatch)
		for {
			r, err := conn.ExecContext(ctx, query, args...)
			if err != nil {
				return res, fmt.Errorf("sweep %s: %w", rule.prefix, err)
			}
			n, err := r.RowsAffected()
			if err != nil {
				return res, err
			}
			res.Deleted[rule.prefix] += n
			if n < sweepBatch {
				break
			}
		}
	}

	if err := c.shrink(ctx, conn, &res); err != nil {
		return res, err
	}
	res.BytesAfter = c.fileSize()
	return res, nil
}

// The one-time VACUUM needs free space on the volume holding the database and
// SQLITE_TMPDIR: a copy of the database in the temporary directory, plus the
// file rewritten through the write-ahead log. Measured on such a volume, a file
// with no free pages needed 2.01 times its size at the peak, less with free
// pages. vacuumHeadroom is the space beyond vacuumPeak times the file for the
// writes that go on meanwhile and the half percent of log frame headers, which
// it covers up to a file of about 16 GiB.
const (
	vacuumPeak     = 2
	vacuumHeadroom = 100 << 20
)

// shrink returns freed pages to the filesystem, converting a database created
// without incremental auto-vacuum first.
func (c *Cache) shrink(ctx context.Context, conn *sql.Conn, res *SweepResult) error {
	var mode int
	if err := conn.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return err
	}
	if mode != 2 {
		if c.path == "" {
			return nil
		}
		size := c.fileSize()
		if free, ok := c.freeBytes(); !ok || free < vacuumPeak*size+vacuumHeadroom {
			log.Printf("cache: not converting to incremental auto-vacuum: %d bytes free for a %d byte file", free, size)
			return nil
		}
		if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `VACUUM`); err != nil {
			return fmt.Errorf("vacuum: %w", err)
		}
		res.Converted = true
	}
	for {
		var free int64
		if err := conn.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
			return err
		}
		if free == 0 {
			break
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, vacuumPages)); err != nil {
			return fmt.Errorf("incremental vacuum: %w", err)
		}
	}
	// The write-ahead log holds the freed pages until a checkpoint truncates
	// the main file. A busy checkpoint is not an error: the next one finishes it.
	var busy, logFrames, checkpointed int
	return conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed)
}

func (c *Cache) fileSize() int64 {
	if c.path == "" {
		return 0
	}
	fi, err := os.Stat(c.path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// volumeFree returns the space available on the volume holding path. It is a
// variable so a test can stand in a volume with a chosen amount free.
var volumeFree = func(path string) (int64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), true //nolint:unconvert // field types differ by OS
}

// freeBytes returns the space available on the volume holding the database.
func (c *Cache) freeBytes() (int64, bool) {
	if c.path == "" {
		return 0, false
	}
	return volumeFree(c.path)
}

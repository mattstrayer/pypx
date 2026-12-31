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

// The sweep writes in short steps and pauses after each one, so the cache
// keeps accepting writes and the readiness check, which waits 2 seconds for
// the write lock, passes while it runs. SQLite has no queue for the lock: a
// waiting writer retries at most every 100 ms (the busy handler's longest
// sleep), and a step issued at once takes the lock again first. Measured on
// 125,000 expired rows, back-to-back steps kept a readiness check waiting past
// its 2 seconds.
const (
	// sweepBatch is the most rows one DELETE removes.
	sweepBatch = 200
	// vacuumPages is the number of pages one incremental_vacuum call frees,
	// 2 MiB of 4 KiB pages. 2000 held the lock for 70 ms on a laptop SSD, and
	// the production volume ran the one-time VACUUM about 20 times slower.
	vacuumPages = 500
	// sweepPause is the wait after each step, longer than the busy handler's
	// longest sleep.
	sweepPause = 150 * time.Millisecond
	// touchEvery limits recording reads to one write per row per day.
	touchEvery = day
)

// pauseAfterWrite runs after each of the sweep's writes, with the write lock
// released. It is a variable so a test can check the lock at each pause.
var pauseAfterWrite = func(ctx context.Context) error {
	t := time.NewTimer(sweepPause)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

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
// with VACUUM, which blocks cache writes, and so fails the readiness check, for
// as long as it runs. VACUUM builds a copy in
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
		ids, err := expiredRows(ctx, conn, rule, cutoff)
		if err != nil {
			return res, fmt.Errorf("sweep %s: %w", rule.prefix, err)
		}
		for len(ids) > 0 {
			batch := ids[:min(len(ids), sweepBatch)]
			ids = ids[len(batch):]
			n, err := deleteExpired(ctx, conn, rule, cutoff, batch)
			if err != nil {
				return res, fmt.Errorf("sweep %s: %w", rule.prefix, err)
			}
			res.Deleted[rule.prefix] += n
			if err := pauseAfterWrite(ctx); err != nil {
				return res, err
			}
		}
	}

	if err := c.shrink(ctx, conn, &res); err != nil {
		return res, err
	}
	res.BytesAfter = c.fileSize()
	return res, nil
}

func expiredCondition(rule retentionRule, cutoff int64) (string, []any) {
	cond := `created_at < ? AND substr(key, 1, ?) = ?`
	args := []any{cutoff, len(rule.prefix), rule.prefix}
	if rule.byRead {
		cond += ` AND COALESCE(accessed_at, created_at) < ?`
		args = append(args, cutoff)
	}
	return cond, args
}

// expiredRows returns the rowids of rule's family past cutoff. It only reads,
// so it holds no write lock while it scans. The scan visits every row older
// than cutoff, nearly the whole table for docs-err:; run inside a DELETE, it
// holds the write lock for 0.4 seconds per family on a 1 GB file on a laptop.
func expiredRows(ctx context.Context, conn *sql.Conn, rule retentionRule, cutoff int64) ([]int64, error) {
	cond, args := expiredCondition(rule, cutoff)
	rows, err := conn.QueryContext(ctx, `SELECT rowid FROM cache WHERE `+cond, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// deleteExpired deletes the rows among ids that are still past cutoff. The
// condition is checked again because a row written or read since the scan is
// no longer expired, and a rowid freed since can belong to a new row.
func deleteExpired(ctx context.Context, conn *sql.Conn, rule retentionRule, cutoff int64, ids []int64) (int64, error) {
	cond, condArgs := expiredCondition(rule, cutoff)
	args := make([]any, 0, len(ids)+len(condArgs))
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, condArgs...)
	query := `DELETE FROM cache WHERE rowid IN (?` + strings.Repeat(`, ?`, len(ids)-1) + `) AND ` + cond
	r, err := conn.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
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
		if err := pauseAfterWrite(ctx); err != nil {
			return err
		}
	}
	_, err := checkpoint(ctx, conn)
	return err
}

// checkpointWait bounds how long the closing checkpoint waits for readers. A
// TRUNCATE checkpoint holds the write lock while it waits for every reader of
// an older snapshot to finish, so with the sweep's 30 seconds a reader that
// stays open holds off every cache write for as long as it reads.
const checkpointWait = 500 * time.Millisecond

// checkpoint copies the write-ahead log into the main file and truncates both,
// which returns the freed pages to the filesystem. It reports busy when a
// reader kept it from finishing. That is not an error: the next checkpoint
// finishes it.
func checkpoint(ctx context.Context, conn *sql.Conn) (busy bool, err error) {
	restore, err := sqlitedsn.BorrowBusyTimeout(ctx, conn, checkpointWait)
	if err != nil {
		return false, err
	}
	defer restore()
	var blocked, logFrames, checkpointed int
	err = conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&blocked, &logFrames, &checkpointed)
	return blocked == 1, err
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

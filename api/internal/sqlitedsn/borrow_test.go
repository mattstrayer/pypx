package sqlitedsn_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/pypx/api/internal/sqlitedsn"
)

// openOneConnectionPool opens a database whose pool holds a single connection,
// so that the connection a test borrows is the one every later caller gets.
func openOneConnectionPool(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", sqlitedsn.File(filepath.Join(t.TempDir(), "t.db")))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func busyTimeout(t *testing.T, ctx context.Context, db *sql.DB) int64 {
	t.Helper()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	var ms int64
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&ms); err != nil {
		t.Fatalf("read busy_timeout: %v", err)
	}
	return ms
}

// A connection that served a borrowed timeout must go back to the pool with the
// 5000 ms the DSN gives every connection (review of the readiness check and the
// sweep, which set 2000 and 30000 and left them on the pooled connection).
func TestBorrowBusyTimeoutPutsTheDSNTimeoutBack(t *testing.T) {
	ctx := context.Background()
	db := openOneConnectionPool(t)

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	restore, err := sqlitedsn.BorrowBusyTimeout(ctx, conn, 30*time.Second)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	var during int64
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&during); err != nil {
		t.Fatalf("read during: %v", err)
	}
	restore()
	_ = conn.Close()

	if during != 30000 {
		t.Errorf("busy_timeout while borrowed = %d ms, want 30000", during)
	}
	if got := busyTimeout(t, ctx, db); got != 5000 {
		t.Errorf("busy_timeout after the borrow = %d ms, want the DSN's 5000", got)
	}
}

// brokenOnRestore is a connection whose one statement, the one that puts the
// DSN's timeout back, fails once armed. A real connection that cannot run a
// PRAGMA is not available to a test: the driver crashes on a closed one.
type brokenOnRestore struct {
	driver.Conn
	armed *atomic.Bool
}

func (c brokenOnRestore) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.armed.Load() && query == `PRAGMA busy_timeout=5000` {
		return nil, errors.New("connection broken")
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c brokenOnRestore) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

type brokenOnRestoreConnector struct {
	dsn   string
	armed *atomic.Bool
}

func (c brokenOnRestoreConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return brokenOnRestore{Conn: conn, armed: c.armed}, nil
}

func (c brokenOnRestoreConnector) Driver() driver.Driver { return &sqlite.Driver{} }

// A connection whose timeout cannot be put back must not return to the pool:
// the next caller would get a connection that keeps the borrowed value.
func TestBorrowBusyTimeoutDiscardsAConnectionItCannotRestore(t *testing.T) {
	ctx := context.Background()
	var armed atomic.Bool
	db := sql.OpenDB(brokenOnRestoreConnector{
		dsn:   sqlitedsn.File(filepath.Join(t.TempDir(), "t.db")),
		armed: &armed,
	})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	restore, err := sqlitedsn.BorrowBusyTimeout(ctx, conn, 2*time.Second)
	if err != nil {
		t.Fatalf("borrow: %v", err)
	}
	armed.Store(true)
	restore()
	_ = conn.Close()
	armed.Store(false)

	if got := busyTimeout(t, ctx, db); got != 5000 {
		t.Errorf("busy_timeout of the next connection = %d ms, want 5000 from a fresh connection", got)
	}
}

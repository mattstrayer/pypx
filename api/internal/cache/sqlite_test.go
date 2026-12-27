package cache

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestCache(t *testing.T) *Cache {
	t.Helper()
	c, err := New(":memory:")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestCacheSetAndGet(t *testing.T) {
	c := newTestCache(t)

	key := "pkg:requests"
	want := []byte(`{"name":"requests"}`)
	ttl := 5 * time.Minute

	if err := c.Set(key, want, ttl); err != nil {
		t.Fatalf("Set: %v", err)
	}

	got, fresh, err := c.Get(key, ttl)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("data mismatch: got %q, want %q", got, want)
	}
	if !fresh {
		t.Error("expected fresh=true for newly-set entry")
	}
}

func TestCacheStale(t *testing.T) {
	c := newTestCache(t)

	key := "pkg:flask"
	value := []byte(`{"name":"flask"}`)
	ttl := 50 * time.Millisecond

	if err := c.Set(key, value, ttl); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Wait long enough for the entry to become stale.
	time.Sleep(100 * time.Millisecond)

	got, fresh, err := c.Get(key, ttl)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got == nil {
		t.Fatal("expected stale data to still be returned, got nil")
	}
	if string(got) != string(value) {
		t.Errorf("data mismatch: got %q, want %q", got, value)
	}
	if fresh {
		t.Error("expected fresh=false for expired entry")
	}
}

func TestCacheMiss(t *testing.T) {
	c := newTestCache(t)

	data, fresh, err := c.Get("nonexistent-key", time.Minute)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if data != nil {
		t.Errorf("expected nil data for cache miss, got %q", data)
	}
	if fresh {
		t.Error("expected fresh=false for cache miss")
	}
}

func TestCacheBusyTimeout(t *testing.T) {
	c := newTestCache(t)

	var timeout int
	if err := c.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if timeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", timeout)
	}
}

func TestPurgeDocsBefore(t *testing.T) {
	c := newTestCache(t)
	keys := []string{
		"docs:httpx:1", "docs-err:httpx:1", "diff:httpx:1:2", "diffjson:httpx:1:2",
		"docs:v1:httpx:1", "docs-err:v1:httpx:1", "diff:v1:httpx:1:2", "diffjson:v1:httpx:1:2",
		"docs:v0:httpx:1", "pkg:httpx", "raw:httpx",
	}
	for _, k := range keys {
		if err := c.Set(k, []byte("x"), 0); err != nil {
			t.Fatal(err)
		}
	}
	n, err := c.PurgeDocsBefore(1)
	if err != nil {
		t.Fatalf("PurgeDocsBefore: %v", err)
	}
	if n != 5 {
		t.Errorf("deleted %d rows, want 5", n)
	}
	gone := map[string]bool{
		"docs:httpx:1": true, "docs-err:httpx:1": true, "diff:httpx:1:2": true,
		"diffjson:httpx:1:2": true, "docs:v0:httpx:1": true,
	}
	for _, k := range keys {
		data, _, err := c.Get(k, 0)
		if err != nil {
			t.Fatal(err)
		}
		if gone[k] && data != nil {
			t.Errorf("%s should be purged", k)
		}
		if !gone[k] && data == nil {
			t.Errorf("%s should be kept", k)
		}
	}
}

// Source: the cache-refresh audit. The pragmas were run with db.Exec, which
// reaches one pooled connection; every other connection ran with busy_timeout 0
// and failed concurrent writes with SQLITE_BUSY. The test holds several
// connections open at once so the pool must create distinct ones.
func TestEveryPooledConnectionHasTheBusyTimeoutAndSyncMode(t *testing.T) {
	c, err := New(t.TempDir() + "/cache.db")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const conns = 6
	held := make([]*sql.Conn, 0, conns)
	defer func() {
		for _, conn := range held {
			_ = conn.Close()
		}
	}()
	for range conns {
		conn, err := c.db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}

	for i, conn := range held {
		var busy, synchronous int
		var journal string
		if err := conn.QueryRowContext(context.Background(), `PRAGMA busy_timeout`).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(context.Background(), `PRAGMA synchronous`).Scan(&synchronous); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(context.Background(), `PRAGMA journal_mode`).Scan(&journal); err != nil {
			t.Fatal(err)
		}
		if busy != 5000 || synchronous != 1 || journal != "wal" {
			t.Errorf("connection %d: busy_timeout=%d synchronous=%d journal_mode=%s, want 5000, 1 (NORMAL), wal", i, busy, synchronous, journal)
		}
	}
}

// Source: the cache-refresh audit reproduced 928 failed writes of 1000 with 25
// goroutines writing 200 KiB values to a file database, while handlers ignored
// the errors and served an uncached answer every time.
func TestConcurrentSetsDoNotFailWithBusy(t *testing.T) {
	c, err := New(t.TempDir() + "/cache.db")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	value := bytes.Repeat([]byte("changelog entry text. "), 200<<10/22)
	const writers, perWriter = 8, 15
	var wg sync.WaitGroup
	var failed atomic.Int32
	var firstErr atomic.Value
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWriter {
				if err := c.Set(fmt.Sprintf("changelog:pkg%d-%d", w, i), value, time.Hour); err != nil {
					failed.Add(1)
					firstErr.CompareAndSwap(nil, err.Error())
				}
			}
		}()
	}
	wg.Wait()

	if failed.Load() != 0 {
		t.Errorf("%d of %d Sets failed, first: %v", failed.Load(), writers*perWriter, firstErr.Load())
	}
}

package worker

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
)

// TestStartSweepsTheCache covers the daily cache sweep from the deploy audit
// (ops-04): a started worker must delete a docs error older than a day from the
// SQLite cache and keep a fresh package row.
func TestStartSweepsTheCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pypx.db")
	c, err := cache.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	for _, key := range []string{"docs-err:v12:numpy:2.1.0", "pkg:requests"} {
		if err := c.Set(key, []byte("cached"), 0); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE cache SET created_at = ? WHERE key LIKE 'docs-err:%'`, time.Now().Add(-48*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	idx, err := search.NewIndex(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	w := New(pypi.NewClient(), c, idx, Config{
		SimpleAPIURL:    srv.URL + "/simple/",
		TopPackagesURL:  srv.URL + "/top.json",
		CacheSweeper:    c,
		SweepFirstAfter: time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	t.Cleanup(func() { cancel(); w.Wait() })

	deadline := time.Now().Add(10 * time.Second)
	for {
		data, _, err := c.Get("docs-err:v12:numpy:2.1.0", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if data == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("docs error older than a day was not swept within 10s of Start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if data, _, err := c.Get("pkg:requests", time.Hour); err != nil || data == nil {
		t.Errorf("fresh package row after sweep = %q, %v; want kept", data, err)
	}
}

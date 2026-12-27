package worker

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/safego"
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

// panickingSweeper panics on its first sweep and succeeds afterwards.
type panickingSweeper struct{ calls atomic.Int32 }

func (p *panickingSweeper) Sweep(context.Context, time.Time) (cache.SweepResult, error) {
	if p.calls.Add(1) == 1 {
		panic("sweep exploded")
	}
	return cache.SweepResult{}, nil
}

// TestSweepLoopSurvivesAPanic follows the AGENTS.md rule that goroutines start
// with safego.Go: a panic in one sweep must be recovered and counted, and the
// next scheduled sweep must still run, not take the API process down.
func TestSweepLoopSurvivesAPanic(t *testing.T) {
	sweeper := &panickingSweeper{}
	w := New(pypi.NewClient(), nil, nil, Config{
		CacheSweeper:    sweeper,
		SweepEvery:      5 * time.Millisecond,
		SweepFirstAfter: time.Millisecond,
	})
	before := safego.Panics()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.sweepLoop(ctx)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for sweeper.calls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("sweeps run = %d after a panic in the first; want a second sweep within 10s", sweeper.calls.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := safego.Panics() - before; got != 1 {
		t.Errorf("recovered panics = %d; want 1", got)
	}
}

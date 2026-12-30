package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/worker"
)

// pypiProjects is about how many projects pypi.org/simple/ listed in December
// 2026: 983,135 entries, sent as 10.7 MB of gzip over HTTP/2.
const pypiProjects = 983_000

// gzipSimpleIndex returns a listing of pypiProjects entries in the document
// shape pypi.org/simple/ answers the JSON Accept header with, gzipped as
// pypi.org sends it.
func gzipSimpleIndex(t *testing.T) []byte {
	t.Helper()
	raw := []byte(`{"meta":{"_last-serial":45983763,"api-version":"1.4"},"projects":[`)
	for i := range pypiProjects {
		if i > 0 {
			raw = append(raw, ',')
		}
		raw = append(raw, `{"_last-serial":`...)
		raw = strconv.AppendInt(raw, int64(1_000_000+i*43), 10)
		raw = append(raw, `,"name":"project-`...)
		raw = strconv.AppendInt(raw, int64(i), 10)
		raw = append(raw, `"}`...)
	}
	raw = append(raw, `]}`...)

	var body bytes.Buffer
	zw, err := gzip.NewWriterLevel(&body, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return body.Bytes()
}

// Source: the shutdown follow-up from the cache-refresh audit. SIGTERM during
// the worker's index sync did not end the real server within 10 seconds, so a
// container stop ended in SIGKILL. Over HTTP/2 a cancelled response body still
// yields what the transport buffered, so the sync kept writing names after the
// worker's context ended; shutdown must instead return within a few seconds.
func TestShutdownReturnsPromptlyWhileTheIndexSyncRuns(t *testing.T) {
	// The body is built before the request so that, as from pypi.org's CDN, the
	// upstream sends faster than the worker writes and the transport's receive
	// buffer is full when shutdown begins.
	listing := gzipSimpleIndex(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/simple/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(listing)
	})
	upstream := httptest.NewUnstartedServer(mux)
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	idx, err := search.NewIndex(filepath.Join(dir, "pypx.db-search"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	c, err := cache.New(filepath.Join(dir, "pypx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	bgWorker := worker.New(pypi.NewClient(pypi.WithBaseURL(upstream.URL)), c, idx, worker.Config{
		SimpleAPIURL:   upstream.URL + "/simple/",
		TopPackagesURL: upstream.URL + "/top-packages.json",
		HTTPClient:     upstream.Client(),
		IndexSyncEvery: time.Hour,
	})
	workerCtx, workerCancel := context.WithCancel(context.Background())
	bgWorker.Start(workerCtx)
	t.Cleanup(func() {
		workerCancel()
		bgWorker.Wait()
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.NotFoundHandler()}
	go func() { _ = srv.Serve(ln) }()

	// The sync is running once its first batch is in the index.
	deadline := time.Now().Add(30 * time.Second)
	for {
		n, err := idx.Count()
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the index sync wrote no batch within 30s")
		}
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	start := time.Now()
	err = shutdown(ctx, srv, workerCancel, bgWorker)
	elapsed := time.Since(start)
	t.Logf("shutdown returned in %s", elapsed)

	if err != nil {
		t.Errorf("shutdown: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("shutdown took %s with the index sync running, want under 3s", elapsed)
	}
}

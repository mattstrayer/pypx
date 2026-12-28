package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"syscall"
	"time"
)

// MinFreeBytes is the free space on the data volume below which the API
// reports itself unavailable. SQLite writes fail once the volume is full, and
// the cache and search index then degrade without any other signal.
const MinFreeBytes = 50 << 20

// healthTimeout bounds the whole readiness probe so a locked database fails
// the check instead of hanging the Docker health check and the public monitor.
const healthTimeout = 4 * time.Second

type cacheReadiness interface{ CheckReady(context.Context) error }

type indexReadiness interface {
	CheckReady(context.Context) (packages int64, err error)
}

// HealthResponse is the body of GET /api/health. Check values are "ok" or a
// short failure word; error text is never exposed.
type HealthResponse struct {
	Status        string            `json:"status"`
	Checks        map[string]string `json:"checks"`
	IndexPackages int64             `json:"index_packages"`
	DiskFreeBytes uint64            `json:"disk_free_bytes"`
}

// NewHealth returns the readiness handler. It answers 200 only when the cache
// and search databases accept a write and read, the search index holds
// packages, and the volume holding databasePath has at least minFreeBytes free.
// Any other state answers 503.
func NewHealth(cache cacheReadiness, index indexReadiness, databasePath string, minFreeBytes uint64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
		defer cancel()

		resp := HealthResponse{Status: "ok", Checks: map[string]string{
			"cache": "ok", "search": "ok", "index": "ok", "disk": "ok",
		}}
		fail := func(check, word string) {
			resp.Checks[check] = word
			resp.Status = "unavailable"
		}

		if err := cache.CheckReady(ctx); err != nil {
			fail("cache", "error")
		}
		count, err := index.CheckReady(ctx)
		resp.IndexPackages = count
		switch {
		case err != nil:
			fail("search", "error")
			fail("index", "unknown")
		case count == 0:
			fail("index", "empty")
		}
		var disk syscall.Statfs_t
		if err := syscall.Statfs(filepath.Dir(databasePath), &disk); err != nil {
			fail("disk", "error")
		} else {
			resp.DiskFreeBytes = uint64(disk.Bavail) * uint64(disk.Bsize) //nolint:unconvert // field types differ by OS
			if resp.DiskFreeBytes < minFreeBytes {
				fail("disk", "low")
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if resp.Status != "ok" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}

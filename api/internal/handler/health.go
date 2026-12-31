package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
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
//
// It logs its first answer and each answer that differs from the one before,
// with the error behind every failed check. The container's log is all a failed
// release prints of the API, so this says which check kept a new API unready;
// the Docker health check asks every 30 seconds, and a steady answer adds no
// line.
func NewHealth(cache cacheReadiness, index indexReadiness, databasePath string, minFreeBytes uint64) http.HandlerFunc {
	var (
		mu     sync.Mutex
		logged string
	)
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
		defer cancel()

		resp := HealthResponse{Status: "ok", Checks: map[string]string{
			"cache": "ok", "search": "ok", "index": "ok", "disk": "ok",
		}}
		var causes []string
		fail := func(check, word, cause string) {
			resp.Checks[check] = word
			resp.Status = "unavailable"
			if cause != "" {
				causes = append(causes, cause)
			}
		}

		if err := cache.CheckReady(ctx); err != nil {
			fail("cache", "error", "cache: "+err.Error())
		}
		count, err := index.CheckReady(ctx)
		resp.IndexPackages = count
		switch {
		case err != nil:
			fail("search", "error", "search: "+err.Error())
			fail("index", "unknown", "")
		case count == 0:
			fail("index", "empty", "search index: no packages")
		}
		var disk syscall.Statfs_t
		if err := syscall.Statfs(filepath.Dir(databasePath), &disk); err != nil {
			fail("disk", "error", "disk: "+err.Error())
		} else {
			resp.DiskFreeBytes = uint64(disk.Bavail) * uint64(disk.Bsize) //nolint:unconvert // field types differ by OS
			if resp.DiskFreeBytes < minFreeBytes {
				fail("disk", "low", fmt.Sprintf("disk: %d MiB free, %d MiB needed", resp.DiskFreeBytes>>20, minFreeBytes>>20))
			}
		}

		// The answer is the status and check words; error text and counts vary
		// between probes of the same failure and would log every probe. The line
		// is written under the lock, so the last line logged is the answer
		// compared against.
		answer := resp.Status + fmt.Sprint(resp.Checks)
		mu.Lock()
		if answer != logged {
			logged = answer
			if resp.Status == "ok" {
				log.Printf("readiness: ok, %d packages in the search index", resp.IndexPackages)
			} else {
				log.Printf("readiness: unavailable: %s", strings.Join(causes, "; "))
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if resp.Status != "ok" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
}

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/search"
)

// Config holds configuration for the background worker.
type Config struct {
	SimpleAPIURL   string
	TopPackagesURL string
	IndexSyncEvery time.Duration
	// RetryBackoff is the wait before the first retry of a failed sync step. It
	// doubles on each further retry.
	RetryBackoff time.Duration
	// RetryAttempts is how many times a sync step runs in one round, the first
	// run included.
	RetryAttempts int
}

// Worker periodically syncs the PyPI Simple API index into the search index.
type Worker struct {
	pypi       *pypi.Client
	cache      cache.Cacher
	index      *search.Index
	httpClient *http.Client
	config     Config
	wg         sync.WaitGroup
}

// New creates a new Worker. Zero-value Config fields are filled with defaults:
// SimpleAPIURL defaults to "https://pypi.org/simple/", IndexSyncEvery defaults to 6h,
// RetryBackoff to 30s and RetryAttempts to 5.
func New(pypiClient *pypi.Client, c cache.Cacher, idx *search.Index, cfg Config) *Worker {
	if cfg.SimpleAPIURL == "" {
		cfg.SimpleAPIURL = "https://pypi.org/simple/"
	}
	if cfg.TopPackagesURL == "" {
		cfg.TopPackagesURL = "https://hugovk.dev/top-pypi-packages/top-pypi-packages-30-days.min.json"
	}
	if cfg.IndexSyncEvery == 0 {
		cfg.IndexSyncEvery = 6 * time.Hour
	}
	// 30s is also how long the PyPI client's circuit breaker stays open, so the
	// first retry after a burst of failed fetches finds it closed again.
	if cfg.RetryBackoff == 0 {
		cfg.RetryBackoff = 30 * time.Second
	}
	if cfg.RetryAttempts == 0 {
		cfg.RetryAttempts = 5
	}
	return &Worker{
		pypi:       pypiClient,
		cache:      c,
		index:      idx,
		httpClient: &http.Client{Timeout: 5 * time.Minute},
		config:     cfg,
	}
}

// SyncIndex fetches the PyPI Simple API index (JSON format) and upserts all
// package names into the search index with empty summary and zero downloads.
func (w *Worker) SyncIndex(ctx context.Context) error {
	log.Printf("worker: starting index sync from %s", w.config.SimpleAPIURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.config.SimpleAPIURL, nil)
	if err != nil {
		return fmt.Errorf("worker: build request: %w", err)
	}
	// Request JSON format — much faster to parse than the 100MB+ HTML page.
	req.Header.Set("Accept", "application/vnd.pypi.simple.v1+json")

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("worker: fetch simple index: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("worker: simple index returned status %d", resp.StatusCode)
	}

	const batchSize = 5000
	batch := make([]search.PackageEntry, 0, batchSize)
	count := 0

	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := w.index.UpsertBatch(batch); err != nil {
			log.Printf("worker: batch upsert failed at %d: %v", count, err)
		} else {
			count += len(batch)
		}
		batch = batch[:0]
	}

	// Stream the response so only one batch of names is in memory at a time.
	if err := decodeProjects(resp.Body, func(name string) {
		batch = append(batch, search.PackageEntry{Name: name})
		if len(batch) >= batchSize {
			flush()
		}
	}); err != nil {
		return fmt.Errorf("worker: decode simple index: %w", err)
	}
	flush()

	log.Printf("worker: index sync complete, upserted %d packages", count)
	return nil
}

// decodeProjects streams a PyPI simple index document and calls fn with the
// name of each entry in its "projects" array. Other top-level keys are skipped.
func decodeProjects(r io.Reader, fn func(name string)) error {
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil {
		return err
	} else if d, ok := tok.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("expected object, got %v", tok)
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if key, _ := tok.(string); key != "projects" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return err
			}
			continue
		}
		tok, err = dec.Token()
		if err != nil {
			return err
		}
		if tok == nil {
			continue // "projects": null
		}
		if d, ok := tok.(json.Delim); !ok || d != '[' {
			return fmt.Errorf("projects: expected array, got %v", tok)
		}
		for dec.More() {
			var p struct {
				Name string `json:"name"`
			}
			if err := dec.Decode(&p); err != nil {
				return err
			}
			fn(p.Name)
		}
		if _, err := dec.Token(); err != nil { // closing ]
			return err
		}
	}
	_, err := dec.Token() // closing }
	return err
}

// SyncDownloads fetches the top PyPI packages dataset and enriches the search
// index with 30-day download counts so results rank by popularity.
func (w *Worker) SyncDownloads(ctx context.Context) error {
	log.Printf("worker: starting downloads sync from %s", w.config.TopPackagesURL)

	dlCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, w.config.TopPackagesURL, nil)
	if err != nil {
		return fmt.Errorf("worker: build downloads request: %w", err)
	}

	resp, err := w.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("worker: fetch top packages: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("worker: top packages returned status %d", resp.StatusCode)
	}

	var data struct {
		Rows []struct {
			Project       string `json:"project"`
			DownloadCount int64  `json:"download_count"`
		} `json:"rows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return fmt.Errorf("worker: decode top packages: %w", err)
	}

	const batchSize = 5000
	batch := make([]search.PackageEntry, 0, batchSize)
	count := 0

	for _, row := range data.Rows {
		batch = append(batch, search.PackageEntry{
			Name:      row.Project,
			Downloads: row.DownloadCount,
		})
		if len(batch) >= batchSize {
			if err := w.index.UpdateDownloadsBatch(batch); err != nil {
				log.Printf("worker: downloads batch update failed at %d: %v", count, err)
			} else {
				count += len(batch)
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := w.index.UpdateDownloadsBatch(batch); err != nil {
			log.Printf("worker: downloads final batch failed: %v", err)
		} else {
			count += len(batch)
		}
	}

	log.Printf("worker: downloads sync complete, updated %d packages", count)
	return nil
}

// SyncTopSummaries fetches PyPI metadata for the top N packages by downloads
// and backfills summary text into packages_meta. The simple-index sync only
// captures package names, so without this step the popular endpoint returns
// empty summaries.
func (w *Worker) SyncTopSummaries(ctx context.Context, topN int) error {
	if topN <= 0 {
		topN = 50
	}
	log.Printf("worker: starting summary sync for top %d packages", topN)

	top, err := w.index.TopByDownloads(ctx, topN)
	if err != nil {
		return fmt.Errorf("worker: read top packages: %w", err)
	}
	if len(top) == 0 {
		log.Printf("worker: no top packages to sync summaries for (downloads not synced yet)")
		return nil
	}

	const concurrency = 5
	sem := make(chan struct{}, concurrency)
	var mu sync.Mutex
	updates := make([]search.PackageEntry, 0, len(top))
	var wg sync.WaitGroup
	var failed atomic.Int32

	for _, entry := range top {
		entry := entry
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()

			resp, err := w.pypi.FetchPackage(fetchCtx, entry.Name)
			if err != nil {
				failed.Add(1)
				log.Printf("worker: summary fetch %q: %v", entry.Name, err)
				return
			}
			summary := resp.Info.Summary
			if summary == "" {
				return
			}
			mu.Lock()
			updates = append(updates, search.PackageEntry{Name: entry.Name, Summary: summary})
			mu.Unlock()
		}()
	}
	wg.Wait()

	// Every fetch failing means PyPI is unreachable, not that these packages have
	// no summary. Report it so the caller retries instead of waiting out the interval.
	if int(failed.Load()) == len(top) {
		return fmt.Errorf("worker: all %d summary fetches failed", len(top))
	}

	if err := w.index.UpdateSummariesBatch(updates); err != nil {
		return fmt.Errorf("worker: update summaries: %w", err)
	}

	// Invalidate cached popular responses so the next request re-renders with
	// the freshly populated summaries instead of waiting out the 6h TTL.
	for limit := 1; limit <= 50; limit++ {
		if err := w.cache.Delete(fmt.Sprintf("popular:%d", limit)); err != nil {
			log.Printf("worker: invalidate popular:%d: %v", limit, err)
		}
	}

	log.Printf("worker: summary sync complete, updated %d packages", len(updates))
	return nil
}

// Start runs a sync round at once, then another every IndexSyncEvery, in a
// single goroutine so rounds never overlap. It returns immediately; use the
// context to stop. Call Wait after cancelling the context to ensure all
// in-flight DB writes complete.
func (w *Worker) Start(ctx context.Context) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.runRound(ctx, "initial")

		ticker := time.NewTicker(w.config.IndexSyncEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.runRound(ctx, "periodic")
			}
		}
	}()
}

// runRound syncs the index, then the downloads (their rows must exist first),
// then the summaries of the top packages. A step that fails is retried so a
// PyPI or top-packages hiccup does not leave search and the popular list empty
// until the next round. A step that keeps failing is given up on so the others
// still run.
func (w *Worker) runRound(ctx context.Context, round string) {
	steps := []struct {
		name string
		run  func(context.Context) error
	}{
		{"index sync", w.SyncIndex},
		{"downloads sync", w.SyncDownloads},
		{"summary sync", func(ctx context.Context) error { return w.SyncTopSummaries(ctx, 50) }},
	}
	for _, step := range steps {
		if !w.runStep(ctx, round, step.name, step.run) {
			return
		}
	}
}

// runStep runs one sync step up to RetryAttempts times, waiting RetryBackoff,
// then twice that, and so on between attempts. It returns false when ctx ended
// first and true otherwise, including when every attempt failed.
func (w *Worker) runStep(ctx context.Context, round, name string, run func(context.Context) error) bool {
	delay := w.config.RetryBackoff
	for attempt := 1; ; attempt++ {
		err := run(ctx)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if attempt >= w.config.RetryAttempts {
			log.Printf("worker: %s %s failed after %d attempts, next round retries: %v", round, name, attempt, err)
			return true
		}
		log.Printf("worker: %s %s error (attempt %d of %d), retrying in %s: %v", round, name, attempt, w.config.RetryAttempts, delay, err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		delay *= 2
	}
}

// Wait blocks until all goroutines started by Start have returned.
// Call this after cancelling the worker context to ensure in-flight DB writes complete.
func (w *Worker) Wait() {
	w.wg.Wait()
}

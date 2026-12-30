package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/safego"
	"github.com/pypx/api/internal/search"
	"golang.org/x/time/rate"
)

// Config holds configuration for the background worker.
type Config struct {
	SimpleAPIURL   string
	TopPackagesURL string
	IndexSyncEvery time.Duration
	// SummaryTop is how many of the most downloaded packages have their summary
	// and keywords read from PyPI so description searches find them.
	SummaryTop int
	// SummaryRate is the most PyPI metadata requests per second the summary
	// backfill sends.
	SummaryRate float64
	// SummaryRefresh is how old a package's summary may be before the backfill
	// reads it again.
	SummaryRefresh time.Duration
	// RetryBackoff is the wait before the first retry of a failed sync step. It
	// doubles on each further retry.
	RetryBackoff time.Duration
	// RetryAttempts is how many times a sync step runs in one round, the first
	// run included.
	RetryAttempts int
	// CacheSweeper trims expired cache rows daily. Nil disables the sweep.
	CacheSweeper CacheSweeper
	// SweepEvery defaults to 24h and SweepFirstAfter to 10 minutes, which keeps
	// the first sweep, and the one-time vacuum it may run, off the start-up
	// path while the index and cache warm.
	SweepEvery      time.Duration
	SweepFirstAfter time.Duration
	// HTTPClient fetches the simple index and the top-packages dataset.
	HTTPClient *http.Client
}

// CacheSweeper removes cache rows past their retention. *cache.Cache implements it.
type CacheSweeper interface {
	Sweep(ctx context.Context, now time.Time) (cache.SweepResult, error)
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
// SimpleAPIURL defaults to "https://pypi.org/simple/", IndexSyncEvery to 6h,
// SummaryTop to 15,000, SummaryRate to 5 requests a second, SummaryRefresh to
// 7 days, RetryBackoff to 30s, RetryAttempts to 5 and HTTPClient to a client
// with a 5 minute timeout.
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
	if cfg.SummaryTop == 0 {
		cfg.SummaryTop = 15000
	}
	if cfg.SummaryRate == 0 {
		cfg.SummaryRate = 5
	}
	if cfg.SummaryRefresh == 0 {
		cfg.SummaryRefresh = 7 * 24 * time.Hour
	}
	// 30s is also how long the PyPI client's circuit breaker stays open, so the
	// first retry after a burst of failed fetches finds it closed again.
	if cfg.RetryBackoff == 0 {
		cfg.RetryBackoff = 30 * time.Second
	}
	if cfg.RetryAttempts == 0 {
		cfg.RetryAttempts = 5
	}
	if cfg.SweepEvery == 0 {
		cfg.SweepEvery = 24 * time.Hour
	}
	if cfg.SweepFirstAfter == 0 {
		cfg.SweepFirstAfter = 10 * time.Minute
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Minute}
	}
	return &Worker{
		pypi:       pypiClient,
		cache:      c,
		index:      idx,
		httpClient: cfg.HTTPClient,
		config:     cfg,
	}
}

// SyncIndex fetches the PyPI Simple API index (JSON format), upserts all
// package names into the search index with empty summary and zero downloads,
// and removes names that no longer appear in a complete listing.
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
	var listing search.NameSet

	// flush checks ctx before every batch. Cancelling the request is not enough
	// to stop the sync: over HTTP/2 a cancelled body still yields what the
	// transport had buffered, up to 4 MB of gzip from pypi.org, which is about
	// 385,000 names, and writing those kept the process alive for seconds after
	// SIGTERM.
	flush := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		if err := w.index.UpsertBatch(batch); err != nil {
			log.Printf("worker: batch upsert failed at %d: %v", count, err)
		} else {
			count += len(batch)
		}
		batch = batch[:0]
		return nil
	}
	stopped := func(err error) error {
		return fmt.Errorf("worker: index sync stopped after %d packages: %w", count, err)
	}

	// Stream the response so only one batch of names is in memory at a time.
	if err := decodeProjects(resp.Body, func(name string) error {
		listing.Add(name)
		batch = append(batch, search.PackageEntry{Name: name})
		if len(batch) >= batchSize {
			return flush()
		}
		return nil
	}); err != nil {
		if ctx.Err() != nil {
			return stopped(ctx.Err())
		}
		return fmt.Errorf("worker: decode simple index: %w", err)
	}
	if err := flush(); err != nil {
		return stopped(err)
	}

	log.Printf("worker: index sync complete, upserted %d packages", count)

	// A body that failed to decode returned above, so only a fully read
	// listing reaches this point; PruneAbsent still refuses one that is far
	// smaller than the index.
	switch pruned, err := w.index.PruneAbsent(ctx, &listing); {
	case err != nil && ctx.Err() != nil:
		return fmt.Errorf("worker: index sync stopped while pruning, after removing %d packages: %w", pruned, ctx.Err())
	case errors.Is(err, search.ErrListingTooSmall), errors.Is(err, search.ErrPruneTooLarge):
		log.Printf("worker: skipped pruning departed packages: %v", err)
	case err != nil:
		log.Printf("worker: prune departed packages failed after %d: %v", pruned, err)
	default:
		log.Printf("worker: pruned %d packages that left the simple index", pruned)
	}
	return nil
}

// decodeProjects streams a PyPI simple index document and calls fn with the
// name of each entry in its "projects" array. Other top-level keys are skipped.
// An error from fn stops the decode and is returned.
func decodeProjects(r io.Reader, fn func(name string) error) error {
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
			if err := fn(p.Name); err != nil {
				return err
			}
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
	matched := 0

	// apply checks ctx, not dlCtx: the download is over, and only shutdown
	// should stop the writes.
	apply := func() error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("worker: downloads sync stopped after %d packages: %w", matched, err)
		}
		n, err := w.index.UpdateDownloadsBatch(batch)
		if err != nil {
			log.Printf("worker: downloads batch update failed after %d: %v", matched, err)
		}
		matched += n
		batch = batch[:0]
		return nil
	}
	for _, row := range data.Rows {
		batch = append(batch, search.PackageEntry{
			Name:      row.Project,
			Downloads: row.DownloadCount,
		})
		if len(batch) >= batchSize {
			if err := apply(); err != nil {
				return err
			}
		}
	}
	if err := apply(); err != nil {
		return err
	}

	log.Printf("worker: downloads sync complete, matched %d of %d packages", matched, len(data.Rows))
	return nil
}

// summaryBatch is how many fetched summaries are written per transaction. A
// small batch keeps each write lock short and makes a long backfill resumable:
// everything flushed is already stamped as read.
const summaryBatch = 100

// summaryConcurrency bounds in-flight PyPI requests; SummaryRate bounds how
// fast they start.
const summaryConcurrency = 4

// summaryMaxFailures is how many PyPI requests in a row may fail before the
// backfill gives up until the next sync. Past that PyPI is down or refusing us,
// and carrying on would only add failures to the circuit breaker that page
// requests share, which opens after five.
const summaryMaxFailures = 4

// SyncTopSummaries reads PyPI metadata for the top N packages by downloads
// whose summary and keywords were never read, or were read longer ago than
// Config.SummaryRefresh, and writes them to the search index. The simple-index
// sync only captures package names, so without this step a description query
// matches nothing and result rows are blank.
//
// Requests go out at Config.SummaryRate per second. The first run reads all N
// packages, which takes an hour at the default rate; later runs read only the
// packages that aged out. An interrupted run resumes where it stopped, because
// each flushed batch is stamped as read. It returns an error when PyPI stopped
// answering, so the caller's retry waits and then resumes.
func (w *Worker) SyncTopSummaries(ctx context.Context, topN int) error {
	if topN <= 0 {
		topN = 50
	}
	names, err := w.index.StaleDetails(topN, time.Now().Add(-w.config.SummaryRefresh))
	if err != nil {
		return fmt.Errorf("worker: read stale summaries: %w", err)
	}
	if len(names) == 0 {
		log.Printf("worker: no top packages need a summary sync")
		return nil
	}
	log.Printf("worker: starting summary sync for %d of the top %d packages", len(names), topN)

	runCtx, stop := context.WithCancel(ctx)
	defer stop()

	type fetched struct {
		details search.PackageDetails
		err     error
	}
	results := make(chan fetched, summaryConcurrency)
	go func() {
		defer close(results)
		var wg sync.WaitGroup
		defer wg.Wait()
		limiter := rate.NewLimiter(rate.Limit(w.config.SummaryRate), 1)
		sem := make(chan struct{}, summaryConcurrency)
		for _, name := range names {
			if err := limiter.Wait(runCtx); err != nil {
				return
			}
			select {
			case sem <- struct{}{}:
			case <-runCtx.Done():
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()

				fetchCtx, cancel := context.WithTimeout(runCtx, 15*time.Second)
				defer cancel()
				resp, err := w.pypi.FetchPackage(fetchCtx, name)
				if err != nil {
					results <- fetched{err: fmt.Errorf("%q: %w", name, err)}
					return
				}
				results <- fetched{details: search.PackageDetails{
					Name:     name,
					Summary:  resp.Info.Summary,
					Keywords: resp.Info.Keywords,
				}}
			}()
		}
	}()

	var batch []search.PackageDetails
	updated, failures, succeeded, failedTotal := 0, 0, 0, 0
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if err := w.index.UpdateDetailsBatch(batch, time.Now()); err != nil {
			log.Printf("worker: update summaries: %v", err)
		} else {
			updated += len(batch)
		}
		batch = batch[:0]

		// Invalidate cached popular responses so the next request re-renders with
		// the freshly populated summaries instead of waiting out the 6h TTL.
		for limit := 1; limit <= 50; limit++ {
			if err := w.cache.Delete(fmt.Sprintf("popular:%d", limit)); err != nil {
				log.Printf("worker: invalidate popular:%d: %v", limit, err)
			}
		}
	}
	stopped := false
	for r := range results {
		switch {
		case r.err == nil:
			failures = 0
			succeeded++
			batch = append(batch, r.details)
			if len(batch) >= summaryBatch {
				flush()
			}
		case errors.Is(r.err, pypi.ErrNotFound), runCtx.Err() != nil:
			// A package gone from PyPI is pruned by the next index sync; a
			// request cut short by shutdown or by our own stop is not a failure.
		default:
			log.Printf("worker: summary fetch %v", r.err)
			failures++
			failedTotal++
			if failures >= summaryMaxFailures && !stopped {
				stopped = true
				stop()
			}
		}
	}
	flush()

	log.Printf("worker: summary sync complete, updated %d packages", updated)
	switch {
	case stopped:
		return fmt.Errorf("worker: summary sync stopped after %d fetches failed in a row", summaryMaxFailures)
	case succeeded == 0 && failedTotal > 0:
		// Every fetch failing means PyPI is unreachable, not that these packages
		// have no summary.
		return fmt.Errorf("worker: all %d summary fetches failed", failedTotal)
	}
	return nil
}

// SweepCache runs one cache sweep and logs what it removed.
func (w *Worker) SweepCache(ctx context.Context) error {
	if w.config.CacheSweeper == nil {
		return nil
	}
	res, err := w.config.CacheSweeper.Sweep(ctx, time.Now())
	if err != nil {
		return fmt.Errorf("worker: cache sweep: %w", err)
	}
	log.Printf("worker: cache sweep %s", res)
	return nil
}

// sweepLoop sweeps once SweepFirstAfter has passed, then every SweepEvery.
func (w *Worker) sweepLoop(ctx context.Context) {
	timer := time.NewTimer(w.config.SweepFirstAfter)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			w.sweepOnce(ctx)
			timer.Reset(w.config.SweepEvery)
		}
	}
}

// sweepOnce runs one sweep through safego so that a panic in it ends only that
// sweep: the loop survives for the next day's, and the API process is not lost.
func (w *Worker) sweepOnce(ctx context.Context) {
	done := make(chan struct{})
	safego.Go("worker.cache-sweep", func() {
		defer close(done)
		if err := w.SweepCache(ctx); err != nil {
			log.Printf("%v", err)
		}
	})
	<-done
}

// Start runs a sync round at once, then another every IndexSyncEvery, in a
// single goroutine so rounds never overlap, and starts the daily cache sweep
// in another. It returns immediately; use the context to stop. Call Wait after
// cancelling the context to ensure all in-flight DB writes complete.
func (w *Worker) Start(ctx context.Context) {
	w.wg.Add(2)

	go func() {
		defer w.wg.Done()
		w.sweepLoop(ctx)
	}()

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
		{"summary sync", func(ctx context.Context) error { return w.SyncTopSummaries(ctx, w.config.SummaryTop) }},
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
			log.Printf("worker: %s %s ended by shutdown: %v", round, name, err)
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

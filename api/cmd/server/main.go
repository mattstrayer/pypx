package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	mw "github.com/pypx/api/internal/middleware"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/conda"
	"github.com/pypx/api/internal/github"
	"github.com/pypx/api/internal/gitlab"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/osv"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/safego"
	"github.com/pypx/api/internal/search"
	"github.com/pypx/api/internal/stats"
	"github.com/pypx/api/internal/worker"
	"github.com/pypx/goopy"
)

// clearMemoryOnSIGHUP empties the memory tier of the cache whenever the process
// receives SIGHUP, until the returned function is called. The Invalidate Cache
// workflow deletes rows straight from the database file, and the memory tier
// answers before SQLite is read, so without this a purge would not reach
// readers until the next restart.
func clearMemoryOnSIGHUP(c *cache.MemoryCache) (stop func()) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-hup:
				c.Clear()
				log.Println("memory cache cleared (SIGHUP)")
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(hup)
		close(done)
	}
}

// prepareDatabases runs the server's synchronous migrations of the database
// that phase names, without starting the listener or any background writers.
// The deploy runs each phase in a one-off container and waits for it apart from
// the server's health window:
//
//   - cache migrates the cache database while the previous release still serves
//     from it. The migrations only add, so the previous release, which a
//     rollback also starts on them, keeps working; its reads go on while a
//     migration holds the write lock, and its cache writes wait and then fail,
//     which loses only answers it would have cached.
//   - search may convert the search index in place, so the deploy runs it only
//     after it has stopped the previous release and saved its index.
//
// Neither deletes the docs of older extractor versions: the server does that
// while it serves.
func prepareDatabases(path, phase string) error {
	start := time.Now()
	switch phase {
	case "cache":
		log.Print("preparing cache database")
		c, err := cache.New(path)
		if err != nil {
			return fmt.Errorf("open cache: %w", err)
		}
		if err := c.Close(); err != nil {
			return fmt.Errorf("close cache: %w", err)
		}
		log.Printf("cache database prepared in %s", time.Since(start))
	case "search":
		log.Print("preparing search index")
		idx, err := search.NewIndex(path + "-search")
		if err != nil {
			return fmt.Errorf("open search index: %w", err)
		}
		if err := idx.Close(); err != nil {
			return fmt.Errorf("close search index: %w", err)
		}
		log.Printf("search index prepared in %s", time.Since(start))
	default:
		return fmt.Errorf("unknown phase %q, want cache or search", phase)
	}
	return nil
}

// openLogged logs that the server is opening what before it starts and how
// long it took once it is open. A failed release prints the API container's
// log, which held nothing while the v1.5.4 API spent 152 seconds in its cache
// database's first-start work: a start that stalls in one of these steps is
// named there only by the line written before it.
func openLogged[T any](what string, open func() (T, error)) (T, error) {
	log.Printf("opening %s", what)
	start := time.Now()
	v, err := open()
	if err == nil {
		log.Printf("%s opened in %s", what, time.Since(start).Round(time.Millisecond))
	}
	return v, err
}

func main() {
	started := time.Now()
	// The server starts itself with this argument to extract one release in a child
	// process. The child serves nothing and opens no database.
	if len(os.Args) > 1 && os.Args[1] == handler.DocsWorkerCommand {
		os.Exit(handler.RunDocsWorker(os.Args[2:], os.Stdout, os.Stderr))
	}

	sqlitePath := os.Getenv("SQLITE_PATH")
	if sqlitePath == "" {
		sqlitePath = "pypx.db"
	}
	if len(os.Args) > 1 && os.Args[1] == "prepare-databases" {
		if len(os.Args) != 3 {
			log.Fatalf("usage: %s prepare-databases cache|search", os.Args[0])
		}
		if err := prepareDatabases(sqlitePath, os.Args[2]); err != nil {
			log.Fatalf("database preparation failed: %v", err)
		}
		return
	}

	releaseSource, err := handler.ParseReleaseSource(os.Getenv("PYPX_RELEASES_SOURCE"))
	if err != nil {
		log.Fatalf("PYPX_RELEASES_SOURCE: %v", err)
	}

	port := os.Getenv("API_PORT")
	if port == "" {
		port = "8080"
	}

	sqliteCache, err := openLogged("cache database", func() (*cache.Cache, error) { return cache.New(sqlitePath) })
	if err != nil {
		log.Fatalf("failed to open cache: %v", err)
	}
	c := cache.NewMemoryCache(sqliteCache, 1000, cache.WithMaxBytes(128<<20))
	defer func() {
		if err := c.Close(); err != nil {
			log.Printf("close cache: %v", err)
		}
	}()

	stopHangup := clearMemoryOnSIGHUP(c)
	defer stopHangup()

	searchIdx, err := openLogged("search index", func() (*search.Index, error) { return search.NewIndex(sqlitePath + "-search") })
	if err != nil {
		log.Fatalf("failed to create search index: %v", err)
	}
	defer func() {
		if err := searchIdx.Close(); err != nil {
			log.Printf("close search index: %v", err)
		}
	}()

	pypiClient := pypi.NewClient()
	pkgHandler := handler.NewPackageHandler(pypiClient, c, handler.WithSearchIndex(searchIdx), handler.WithReleaseSource(releaseSource))

	ghToken := os.Getenv("GITHUB_TOKEN")
	var ghOpts []github.Option
	if ghToken != "" {
		ghOpts = append(ghOpts, github.WithToken(ghToken))
	}
	ghClient := github.NewClient(ghOpts...)

	glToken := os.Getenv("GITLAB_TOKEN")
	var glOpts []gitlab.Option
	if glToken != "" {
		glOpts = append(glOpts, gitlab.WithToken(glToken))
	}
	glClient := gitlab.NewClient(glOpts...)

	changelogHandler := handler.NewChangelogHandler(ghClient, glClient, c, pkgHandler)

	statsClient := stats.NewClient()
	statsHandler := handler.NewStatsHandler(statsClient, c)

	osvClient := osv.NewClient()
	securityHandler := handler.NewSecurityHandler(osvClient, c, pkgHandler)
	summaryHandler := handler.NewSummaryHandler(pkgHandler, osvClient)

	condaClient := conda.NewClient()
	extrasHandler := handler.NewExtrasHandler(pypiClient, condaClient, ghClient, pkgHandler, c)

	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("find the server binary to start docs workers from: %v", err)
	}
	docsHandler := handler.NewDocsHandler(pypiClient, c, handler.WithExtractionWorker(exe, releaseSource))

	searchHandler := handler.NewSearchHandler(searchIdx)
	popularHandler := handler.NewPopularHandler(searchIdx, c)
	sitemapHandler := handler.NewSitemapHandler(searchIdx, sqliteCache)
	llmsHandler := handler.NewLLMSHandler(searchIdx)
	compareHandler := handler.NewCompareHandler(pkgHandler, pypiClient, osvClient, searchIdx)
	diffHandler := handler.NewDiffHandler(pypiClient, c, docsHandler, changelogHandler, pkgHandler)

	bgWorker := worker.New(pypiClient, c, searchIdx, worker.Config{CacheSweeper: sqliteCache})
	workerCtx, workerCancel := context.WithCancel(context.Background())
	bgWorker.Start(workerCtx)

	// Docs rows are keyed by extractor version, so the server never reads those
	// of another version, and deleting them can wait until it serves.
	safego.Go("purge old docs cache", func() {
		start := time.Now()
		n, err := sqliteCache.PurgeDocsBefore(workerCtx, goopy.ExtractorVersion)
		if err != nil {
			log.Printf("purge old docs cache: stopped after %d rows: %v", n, err)
			return
		}
		log.Printf("purged %d stale docs cache rows in %s", n, time.Since(start))
	})

	limiter := mw.NewRateLimiter(30, 60) // 30 req/s sustained, burst of 60
	r := newRouter(apiHandlers{
		Package:   pkgHandler,
		Changelog: changelogHandler,
		Stats:     statsHandler,
		Security:  securityHandler,
		Summary:   summaryHandler,
		Extras:    extrasHandler,
		Docs:      docsHandler,
		Search:    searchHandler,
		Popular:   popularHandler,
		Sitemap:   sitemapHandler,
		LLMS:      llmsHandler,
		Compare:   compareHandler,
		Diff:      diffHandler,
		Health:    handler.NewHealth(sqliteCache, searchIdx, sqlitePath, handler.MinFreeBytes),
	}, limiter.Limit)

	srv := &http.Server{
		Addr:        ":" + port,
		Handler:     r,
		ReadTimeout: 15 * time.Second,
		// Must exceed the 60s docs/diff handler timeout above (its clock starts
		// on header-read, same as this one) — and Caddyfile's edge write timeout
		// must in turn exceed this, so a cold docs.txt extraction is never
		// severed at the origin before Caddy's proxy has a chance to.
		WriteTimeout:   75 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	// Graceful shutdown on SIGINT / SIGTERM.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Printf("server listening on :%s, %s after start", port, time.Since(started).Round(time.Millisecond))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-quit
	log.Println("shutting down server...")

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	err = shutdown(ctx, srv, workerCancel, bgWorker)
	cancel()
	limiter.Close()
	if err != nil {
		// Returning still runs the deferred closes: a log.Fatalf here would skip
		// them and leave the databases unclosed.
		log.Printf("shutdown incomplete: %v", err)
	}
	log.Println("server stopped")
}

// shutdownTimeout bounds shutdown. Docker sends SIGKILL 10 seconds after
// SIGTERM by default, and the databases close after shutdown returns, so the
// budget leaves them two seconds.
const shutdownTimeout = 8 * time.Second

// shutdown stops the HTTP server and the background worker together and waits
// for both until ctx ends. stopWorker cancels the worker's context. When ctx
// ends first, it closes the server's remaining connections and returns what
// did not stop.
func shutdown(ctx context.Context, srv *http.Server, stopWorker context.CancelFunc, w *worker.Worker) error {
	stopWorker()
	workerDone := make(chan struct{})
	go func() {
		w.Wait()
		close(workerDone)
	}()

	var errs []error
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		errs = append(errs, fmt.Errorf("http server: %w", err))
	}
	select {
	case <-workerDone:
	case <-ctx.Done():
		errs = append(errs, fmt.Errorf("background worker still running: %w", ctx.Err()))
	}
	return errors.Join(errs...)
}

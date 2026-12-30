package main

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"

	"github.com/pypx/api/internal/handler"
	mw "github.com/pypx/api/internal/middleware"
)

// apiHandlers holds the handlers newRouter mounts.
type apiHandlers struct {
	Package   *handler.PackageHandler
	Changelog *handler.ChangelogHandler
	Stats     *handler.StatsHandler
	Security  *handler.SecurityHandler
	Summary   *handler.SummaryHandler
	Extras    *handler.ExtrasHandler
	Docs      *handler.DocsHandler
	Search    *handler.SearchHandler
	Popular   *handler.PopularHandler
	Sitemap   *handler.SitemapHandler
	LLMS      *handler.LLMSHandler
	Compare   *handler.CompareHandler
	Diff      *handler.DiffHandler
	// Health is the readiness check; see handler.NewHealth.
	Health http.HandlerFunc
}

// newRouter builds the API router. limit is the rate limiter's middleware; it
// must stay ahead of mw.NegotiateText so a 429 is never negotiated.
func newRouter(h apiHandlers, limit func(http.Handler) http.Handler) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   []string{"http://localhost:3000", "https://pypx.app"},
		AllowedMethods:   []string{"GET", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Content-Type"},
		AllowCredentials: false,
		MaxAge:           300,
	}))

	r.Use(limit)
	r.Use(mw.NegotiateText)

	// Most routes get a 30s timeout.
	r.Group(func(r chi.Router) {
		r.Use(middleware.Timeout(30 * time.Second))
		r.Get("/api", handler.APIRoot)
		r.Get("/api/", handler.APIRoot)
		r.Get("/api/health", h.Health)
		r.Get("/api/openapi.json", handler.OpenAPI)
		r.Get("/api/packages/{name}", h.Package.Serve)
		r.Get("/api/packages/{name}/versions", h.Package.GetVersions)
		r.Get("/api/packages/{name}/versions/{version}/files", h.Package.GetReleaseFileLinks)
		r.Get("/api/packages/{name}/dependencies", h.Package.GetDependencies)
		r.Get("/api/packages/{name}/changelog", h.Changelog.Get)
		r.Get("/api/packages/{name}/changelog.txt", h.Changelog.GetText)
		r.Get("/api/packages/{name}/stats", h.Stats.Get)
		r.Get("/api/packages/{name}/stats.txt", h.Stats.GetText)
		r.Get("/api/packages/{name}/security", h.Security.Get)
		r.Get("/api/packages/{name}/security.txt", h.Security.GetText)
		r.Get("/api/packages/{name}/summary.txt", h.Summary.Get)
		r.Get("/api/packages/{name}/extras", h.Extras.Get)
		r.Get("/api/packages/{name}/extras.txt", h.Extras.GetText)
		r.Get("/api/search", h.Search.Search)
		r.Get("/api/search.txt", h.Search.SearchText)
		r.Get("/api/compare", h.Compare.GetJSON)
		r.Get("/api/compare.txt", h.Compare.Get)
		r.Get("/api/popular", h.Popular.Get)
		r.Get("/api/popular.txt", h.Popular.GetText)
		r.Get("/api/sitemap/popular", h.Sitemap.Popular)
		r.Get("/api/sitemap/cached", h.Sitemap.Cached)
		r.Get("/llms.txt", h.LLMS.ServeHTTP)
	})

	// Docs route needs extended timeout: goopy downloads + parses a wheel (typically <2s, but large packages can take longer).
	r.With(middleware.Timeout(60*time.Second)).Get("/api/packages/{name}/docs", h.Docs.Get)
	r.With(middleware.Timeout(60*time.Second)).Get("/api/packages/{name}/docs/status", h.Docs.GetStatus)
	r.With(middleware.Timeout(60*time.Second)).Get("/api/packages/{name}/docs.txt", h.Docs.GetText)
	r.With(middleware.Timeout(60*time.Second)).Get("/api/packages/{name}/docs/{symbol}", h.Docs.GetSymbol)
	r.With(middleware.Timeout(60*time.Second)).Get("/api/packages/{name}/symbols.txt", h.Docs.GetSymbols)
	r.With(middleware.Timeout(60*time.Second)).Get("/api/packages/{name}/diff", h.Diff.GetJSON)
	r.With(middleware.Timeout(60*time.Second)).Get("/api/packages/{name}/diff.txt", h.Diff.Get)

	return r
}

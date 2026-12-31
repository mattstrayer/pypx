# Go API

The Go API is the data layer of pypx. It is a lightweight chi-based HTTP server that fetches from multiple external sources, enriches raw data, caches results, and serves JSON.

**Source:** `api/`  
**Entry point:** `api/cmd/server/main.go` (routes: `api/cmd/server/router.go`)  
**Listen port:** `8080`

## Routing

All routes have a **30-second timeout** except `/api/packages/{name}/docs` which has **60 seconds** (to accommodate wheel download, goopy parse time and starting its worker process).

```mermaid
graph TD
    Router["chi Router"]
    Router --> Health["GET /api/health"]
    Router --> Pkg["GET /api/packages/{name}"]
    Router --> Versions["GET /api/packages/{name}/versions"]
    Router --> Deps["GET /api/packages/{name}/dependencies"]
    Router --> Stats["GET /api/packages/{name}/stats?period=4w|3m|6m"]
    Router --> Changelog["GET /api/packages/{name}/changelog"]
    Router --> Security["GET /api/packages/{name}/security"]
    Router --> Extras["GET /api/packages/{name}/extras"]
    Router --> Docs["GET /api/packages/{name}/docs\n(60s timeout)"]
    Router --> Search["GET /api/search?q=...&limit=20"]
    Router --> Popular["GET /api/popular"]
    
    Router --> LLMS["GET /llms.txt"]
    Router --> PkgTxt["GET /api/packages/{name}.txt"]
    Router --> ChangelogTxt["GET /api/packages/{name}/changelog.txt"]
    Router --> SecurityTxt["GET /api/packages/{name}/security.txt"]
    Router --> ExtrasTxt["GET /api/packages/{name}/extras.txt"]
    Router --> SummaryTxt["GET /api/packages/{name}/summary.txt"]
    Router --> SearchTxt["GET /api/search.txt?q=...&limit="]
    Router --> DocsTxt["GET /api/packages/{name}/docs.txt?prefix="]
    Router --> SymbolTxt["GET /api/packages/{name}/docs/{symbol}.txt"]
    Router --> SymbolsSearchTxt["GET /api/packages/{name}/symbols.txt?q="]
    Router --> DiffTxt["GET /api/packages/{name}/diff.txt?from=&to="]
    Router --> CompareTxt["GET /api/compare.txt?pkgs="]
```

## Endpoints

Cache TTLs below are for fresh responses. See [HTTP cache headers](caching.md#http-cache-control-headers) for the shorter `max-age` sent with stale responses.

| Endpoint | Handler | Cache TTL | Notes |
|---|---|---|---|
| `GET /api/health` | `handler.NewHealth` | — | Readiness: 200 when both databases take a write, the search index has packages and `/data` has 50 MiB free; otherwise 503 |
| `GET /api/packages/{name}` | `PackageHandler.Get` | 1 hour | Core enriched metadata |
| `GET /api/packages/{name}/versions` | `PackageHandler.GetVersions` | 1 hour | All releases with file lists; a release whose files are all yanked carries `yanked` and `yanked_reason` |
| `GET /api/packages/{name}/versions/{version}/files` | `PackageHandler.GetReleaseFileLinks` | 1 hour | Published core metadata and provenance links by filename; loaded separately from the file list |
| `GET /api/packages/{name}/dependencies` | `PackageHandler.GetDependencies` | 1 hour | Parsed PEP 508 requires_dist; each entry keeps its environment marker, and extras are grouped by their PEP 685 normalized name |
| `GET /api/packages/{name}/stats` | `StatsHandler.Get` | 24 hours | Download trends over complete Monday-to-Sunday weeks, each labelled by its Monday; `502` when pypistats could not be reached |
| `GET /api/packages/{name}/changelog` | `ChangelogHandler.Get` | 7 days | Rendered markdown/HTML |
| `GET /api/packages/{name}/security` | `SecurityHandler.Get` | 24 hours | OSV vulnerability advisories |
| `GET /api/packages/{name}/extras` | `ExtrasHandler.Get` | 24 hours | Type support (py.typed before stubs), PEP 792 project status, conda-forge, repo info |
| `GET /api/packages/{name}/docs` | `DocsHandler.Get` | Indefinite | goopy API docs per version |
| `GET /api/search` | `SearchHandler.Search` | HTTP header 5m | FTS5 search results |
| `GET /api/popular` | `PopularHandler.Get` | 1 hour | Top packages by downloads |
| `GET /llms.txt` | `LLMSHandler.ServeHTTP` | 1 hour | Plain-text discovery index |
| `GET /api/packages/{name}.txt` | `PackageHandler.GetText` | 1 hour | Plain-text package metadata |
| `GET /api/packages/{name}/changelog.txt` | `ChangelogHandler.GetText` | 7 days | Plain-text markdown changelog |
| `GET /api/packages/{name}/security.txt` | `SecurityHandler.GetText` | 24 hours | Plain-text vulnerability list |
| `GET /api/packages/{name}/extras.txt` | `ExtrasHandler.GetText` | 24 hours | Plain-text extras (type, conda, repo) |
| `GET /api/packages/{name}/summary.txt` | `PackageHandler.GetSummary` | 1 hour | Plain-text agent briefing |
| `GET /api/search.txt` | `SearchHandler.SearchText` | HTTP header 5m | TSV search results |
| `GET /api/packages/{name}/docs.txt` | `DocsHandler.GetText` | Indefinite | Plain-text API docs with optional prefix filter |
| `GET /api/packages/{name}/docs/{symbol}.txt` | `DocsHandler.GetSymbolText` | Indefinite | Plain-text single symbol (dotted path) |
| `GET /api/packages/{name}/symbols.txt` | `DocsHandler.SearchSymbols` | Indefinite | TSV symbol search with filters |
| `GET /api/packages/{name}/diff.txt` | `DiffHandler.Get` | Indefinite | Markdown diff between two versions |
| `GET /api/compare.txt` | `CompareHandler.Get` | 1 hour | Side-by-side comparison of up to 5 packages |

## Enrichment Pipeline

The core package endpoint (`GET /api/packages/{name}`) does the most work. When the cache misses, it fetches the raw PyPI response and runs it through the enrichment layer.

```mermaid
graph TD
    PyPI["pypi.org/pypi/{name}/json"] --> Raw["Raw PyPI Response\n(Info + Releases + URLs)"]
    Raw --> E1["enrichment: ParseDependencies\nrequires_dist → required[] + extras{}"]
    Raw --> E2["enrichment: AnalyzeWheels\ninstall size, platform coverage"]
    Raw --> E3["enrichment: ParsePythonVersions\nrequires_python → min version + constraint"]
    Raw --> E4["enrichment: ComputeCadence\nreleases in 12mo, avg days between, quarterly counts"]
    Raw --> E5["enrichment: ExtractMaintainers\nauthor/maintainer fields → structured Maintainer[]"]
    E1 & E2 & E3 & E4 & E5 --> Merge["Merged EnrichedPackage response"]
    Merge --> Cache["SQLite Cache\nTTL: 1 hour"]
    Merge --> JSON["JSON response to client"]
```

All enrichment functions are pure — no I/O, no side effects. They live in `api/internal/enrichment/`.

## Package Name Validation

Package names are validated before any external call is made. Valid characters: alphanumeric, hyphen (`-`), underscore (`_`), dot (`.`), up to 255 characters. PyPI sets no name limit of its own, and its edge answers 414 once a URL passes a few KB, so the cap keeps hostile names out of upstream requests and cache keys. Invalid names return 400 immediately. This prevents cache poisoning and unnecessary upstream requests.

Valid names are then normalized per PEP 503 (lowercase, each run of `-`, `_` and `.` becomes one `-`) before any cache key or upstream request, so `Typing_Extensions` and `typing--extensions` share one entry and one PyPI fetch. A stats response still echoes the name as the caller typed it.

`GET /api/packages/{name}/security` accepts an optional `?version=`. A version that is not well formed is a 400. A package PyPI does not know is a 404, and a version it never released is a 400, both before any OSV request or cache write.

## Upstream Circuit Breakers

The PyPI, GitHub and GitLab clients each guard their requests with a circuit breaker (`api/internal/circuitbreaker`): five consecutive failures open it for 30 seconds, then one probe request decides whether it closes. Only a failing upstream counts: transport errors, 5xx, 429 and 408. A 404 or any other ordinary refusal shows the upstream is up and closes the breaker. GitHub rate-limit answers (a 429, or a 403 with an exhausted quota or a `Retry-After`) also show it is up: the client's rate-limit gate, not the breaker, holds requests back until the quota resets, and a probe that gets one closes the breaker. A request the caller cancels, or whose own deadline expires, counts for nothing. A probe that never reports back is replaced after one cooldown.

## Rate Limiting

The API allows 30 requests per second with a burst of 60 per IPv4 address or IPv6 /64 prefix, and tracks at most 50,000 buckets at once. The client address is the web server's `X-Pypx-Visitor-IP` where honored (below), then the `X-Real-IP` header Caddy sets from the connecting visitor, then the connection peer. The API never reads `CF-Connecting-IP` or `X-Forwarded-For`: a client that reaches the origin directly controls both.

Server-side page renders reach the API from the web container, not from the visitor. `useApi` therefore sends the visitor's address in `X-Pypx-Visitor-IP`. The API honors that header only on a request whose peer is a loopback or private address and that has no `X-Forwarded-For`: Caddy adds that header to every request it proxies and forwards any header a client sends, so a request through Caddy can never name its own bucket. Stripping `X-Forwarded-For` in the Caddyfile would break that guarantee. The web server's own `/api/*` proxy blanks the header on requests it relays for clients. Without the header, every render shares the web container's bucket.

## CORS

The API allows cross-origin requests from `http://localhost:3000` (dev) and `https://pypx.app` (prod). Only `GET` and `OPTIONS` methods are permitted.

## Graceful Shutdown

On `SIGINT` or `SIGTERM`, the server stops accepting new connections and stops the background worker, which ends its sync before the next batch it would write. It waits up to 8 seconds for in-flight requests and the worker, closes any connections still open, then closes the databases and exits. Docker sends `SIGKILL` 10 seconds after `SIGTERM` by default, so the 8 seconds leave the databases time to close.

## Response Shape (Package Endpoint)

The `GET /api/packages/{name}` response merges PyPI data with enrichments:

```
{
  name, version, summary, description, description_content_type,
  home_page, project_url, docs_url, requires_python,
  license, keywords, classifiers[],

  // enriched
  maintainers[]:     { name, email }
  dependencies:      { required[], extras{name: []} }
  python_versions:   { min_version, constraint }
  wheels:            { install_size_bytes, formats[], platforms[] }
  cadence:           { releases_last_12mo, avg_days_between, quarterly[], last_release_at }

  // from PyPI URLs
  latest_files[]:    { filename, size, upload_time, python_version, requires_python, digests{} }
}
```

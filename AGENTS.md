# pypx — CLAUDE.md

## What this project is

pypx is a modern frontend for PyPI (Python Package Index). It enriches PyPI's public data with search, dependency analysis, download stats, changelogs, security advisories, and API docs. Live at **https://pypx.app**.

## Commands

The root `Makefile` is the source of truth for dev, test, lint and gentypes commands; run `make help`.

## Rules not visible in the code

- After changing a Go response struct, run `cd api && go run ./cmd/gentypes -out ../web/app/types/api.gen.ts` and commit the result. `web/app/types/api.gen.ts` is generated; never edit it by hand.
- Start every goroutine in handler, cache and changelog code with `safego.Go`, never a bare `go func()`. chi's Recoverer protects only the request goroutine, so a panic anywhere else ends the whole API process; `safego.Go` recovers, logs and counts it.
- Run web checks through the root `make` targets, which run mise from a mise home in `.tools/mise` (`scripts/web-tool.sh`). Never run `mise exec`, `mise which` or `mise ls` against the user's own mise home for a check: each deletes every version that `mise upgrade` replaced more than `upgrade.prune_after` (24h by default) ago, though other projects may still use it.
- Brand fonts must ship self-hosted (Geist), never from a third-party host. `make check-fonts` enforces this after a web build, and CI runs it in `web-build`.

## Patterns to Follow

### Cache keys
```
raw:{name}              Raw PyPI JSON response
simple:{name}           PyPI Simple API project index: status, file links, and release history when PYPX_RELEASES_SOURCE is compare or simple
pkg:{name}              Enriched package response (pkg:compare:{name}, pkg:simple:{name} in those modes)
stats:{name}:{period}   Download stats (period: 4w, 3m, 6m)
changelog:{name}        Rendered changelog HTML
docs:v{ExtractorVersion}:{name}:{version}   API docs (indefinite TTL; bump goopy.ExtractorVersion when extraction output changes)
docs-err:v{ExtractorVersion}:{name}:{version}  Docs extraction error (5 min TTL)
```

### Handler structure
Every handler reads through `cache.LoadJSON` (or `cache.Load`): a fresh row is returned, a stale row is returned and rebuilt in the background, and a miss is built once however many requests ask. The build must report an upstream failure as an error, or mark its value `Partial`; either way nothing is stored, so a failure is never cached as an answer.

Package metadata and its release history are two inputs: `raw:{name}` and, in `simple` mode, `simple:{name}`. Read them together through `PackageHandler.loadPackageData` and take `Cache-Control` and a derived row's freshness from its `Fresh()`, which is true only when both were fresh. Diffs and release file links deliberately read `ReleasesFresh` alone and ignore the raw row's age; another route that drops an input makes that choice just as explicitly.

### Changelog source interface
```go
type Source interface {
    Fetch(ctx context.Context) ([]Entry, error)
    Priority() int
}
```
Registry fires all sources concurrently, picks first non-empty result by ascending priority number.

### Enrichment functions
All enrichment is pure functions in `api/internal/enrichment/`. Input: raw PyPI data. Output: computed structs. No side effects, no I/O.

### Frontend data loading
- **SSR (blocking):** Package metadata (`/api/packages/{name}`) — fetched server-side via `useAsyncData`
- **Client-side (parallel, non-blocking):** Changelog, security, extras, docs — loaded after hydration with `server: false`
- **Also:** `/packages/{name}/docs` also fetches docs on the server with a 2 s budget to render its symbol index (no index means `noindex`). Diff and compare load client-side only. A failed client fetch shows `FetchError` with Retry; `useApi` sets `retry: 0`.

## SQL Gotcha

Always use `?` placeholders, not `$1`/`$2`. modernc.org/sqlite uses `?` binding syntax.

```go
// Correct
db.QueryRow("SELECT value FROM cache WHERE key = ?", key)

// Wrong — will break
db.QueryRow("SELECT value FROM cache WHERE key = $1", key)
```

## Cache TTLs

| Endpoint | TTL | Notes |
|---|---|---|
| Package metadata | 1 hour | Stale-while-revalidate |
| Stats | 24 hours | Stale-while-revalidate |
| Changelog | 7 days | Stale-while-revalidate |
| Security | 24 hours | Stale-while-revalidate |
| Extras | 24 hours | Stale-while-revalidate |
| Docs | Indefinite | Keyed by version — never stale |
| Docs errors | 5 minutes | Short TTL to allow retry |
| Search | 5 min (HTTP header) | Not in SQLite cache |

## GitHub/GitLab Tokens

Both are optional. Without `GITHUB_TOKEN`, GitHub API is rate-limited to 60 req/hr (per IP). With token: 5,000 req/hr. Set in `.env` for local dev or as Docker env vars in production. GitLab token similarly optional — only needed for packages hosted on GitLab.

## goopy (Python Doc Extraction)

The Go API extracts Python API documentation using the `goopy` library (`goopy/` directory), each extraction in a child process (below). goopy downloads wheels from PyPI, parses Python source with a recursive-descent parser, and extracts structured documentation (functions, classes, parameters, docstrings, type annotations).

The `/api/packages/{name}/docs` route has a **60-second timeout** (vs. 30s for all other routes) to accommodate wheel download + goopy parse time.

Each extraction runs in a child process: the API re-executes its own binary as `goopy-worker -memory MiB -cpu DURATION -releases-source SOURCE -- name version` (`api/internal/handler/docsworker.go`; the process plumbing and limits are in `api/internal/isolate`). The worker limits itself, resolves stubs and writes the encoded docs, framed by their length, to stdout; it gets no environment beyond proxy and certificate variables, so the API passes its `PYPX_RELEASES_SOURCE` mode as `-releases-source`. `main` must answer `goopy-worker` before it reads config or opens a database. The API kills the worker when the work context ends. A limit hit or kill by signal is stored as a `too_large` result; any other worker failure writes a `docs-err` row, so repeats are refused for its 5 minutes. The extraction budget still admits work, and `minExtractionCost` (16 MiB) is the least a worker holds.

## External Services

| Service | Used for | Auth |
|---|---|---|
| `pypi.org/pypi/{name}/json` | Package metadata | None |
| `pypi.org/simple/?format=application/vnd.pypi.simple.v1+json` | All package names (780K+) | None |
| `pypistats.org/api/packages/{name}/...` | Download stats | None |
| `api.github.com` | Releases, tags, raw files, repo info | Optional token |
| `gitlab.com/api/v4` | GitLab releases, files | Optional token |
| `api.osv.dev` | CVE/vulnerability data | None |
| `conda.anaconda.org` | conda-forge availability | None |
| `hugovk.dev/top-pypi-packages/...` | Top 30-day download counts | None |

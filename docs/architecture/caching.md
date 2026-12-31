# Caching

pypx uses a two-tier cache: a fast in-memory LRU layer in front of a persistent SQLite TTL store. All API responses (except search) pass through this cache.

**Source:** `api/internal/cache/`

## Architecture

Handlers read through `cache.Load` (`cache/load.go`), which decides what a lookup costs:

```mermaid
graph TD
    Request["Incoming request"] --> Get{"Cache lookup\n(memory, then SQLite)"}

    Get -->|"Fresh"| Return1["Return cached value"]

    Get -->|"Stale"| StaleReturn["Return stale value immediately"]
    StaleReturn -->|"Last build failed, wait not over"| Wait["No rebuild yet\n(wait: 30 s, doubling to 5 min)"]
    StaleReturn -->|"Otherwise"| Background["Rebuild in the background\n(one build per key)"]

    Get -->|"Miss"| Build["Build from the live source\n(PyPI / GitHub / OSV / etc.)\none build per key, however many requests wait"]
    Background --> Build
    Build -->|"Complete"| Store["Store in SQLite and memory"]
    Build -->|"Partial or failed"| Skip["Store nothing\nstale value stays"]
    Store --> Return3["Return value"]
    Skip --> Return3
```

## Memory Cache (`cache/memory.go`)

An LRU (least-recently-used) cache in front of SQLite, bounded to **1,000 entries and 128 MiB**.

- Initialized at startup: `cache.NewMemoryCache(sqliteCache, 1000, cache.WithMaxBytes(128<<20))`
- On a hit: returns the value immediately, no disk I/O
- On a miss: delegates to SQLite, then promotes the result to memory
- On eviction: removes the oldest entry when either bound is exceeded
- Not persisted — cleared on process restart (SQLite serves as the durable backing store)
- `Clear()` empties it. The API calls it on `SIGHUP`, which the Invalidate Cache workflow sends after deleting rows from SQLite; without it the memory tier would keep serving the purged rows until restart.

## SQLite Cache (`cache/sqlite.go`)

A persistent TTL-based key-value store backed by SQLite.

**Schema:**
```sql
CREATE TABLE cache (
    key        TEXT    PRIMARY KEY,
    value      BLOB    NOT NULL,
    created_at INTEGER NOT NULL  -- Unix timestamp
)
```

WAL mode is enabled for concurrent read performance (multiple goroutines can read simultaneously without blocking).

SQLite pragmas belong to one connection, and `database/sql` opens and recycles connections on its own, so `busy_timeout`, `journal_mode` and `synchronous` are set in the DSN (`internal/sqlitedsn`) and apply to every pooled connection. The cache adds `auto_vacuum(INCREMENTAL)` to the DSN, because the mode is fixed when a new file's first table is created and a `PRAGMA` run after opening no longer takes. A pragma run with `db.Exec` would reach only the connection that happened to serve it, and concurrent writes on the others would fail at once with `SQLITE_BUSY`. The search index uses the same DSN, with `_txlock=immediate` because all its transactions write.

**Operations:**
- `Get(key, ttl)` — returns `(value, fresh bool, err)`. If `created_at + ttl < now`, returns value with `fresh=false`. A stale row is never deleted.
- `Set(key, value, ttl)` — upserts with current timestamp; the ttl is not stored. A failed write is logged (once a minute per key prefix) and returned.
- `Delete(key)` — explicit invalidation.

## Load: stale-while-revalidate, one build per key

`cache.Load(ctx, cacher, key, ttl, fetch)` and the typed `cache.LoadJSON` serve package metadata (`raw:`), Simple release indexes (`simple:`), stats, security, extras, changelog and popular.

```mermaid
sequenceDiagram
    participant Client
    participant Handler
    participant Cache
    participant Source as Live Source

    Client->>Handler: GET /api/packages/requests/security
    Handler->>Cache: Get("security:v2:requests:2.32.3", ttl=24h)
    Cache-->>Handler: Stale value (fresh=false)
    Handler-->>Client: Stale value (immediate response)
    Note over Handler: One build per key
    Handler->>Source: Fetch fresh data
    Source-->>Handler: Fresh data
    Handler->>Cache: Set("security:v2:requests:2.32.3", fresh data)
    Note over Handler: Next request gets fresh data
```

- **One build per key.** Concurrent misses for a key, and a stale refresh running at the same time, share one fetch (`singleflight`). Twenty visitors at a cold cache cost one upstream call.
- **The build outlives the request.** It runs on a context detached from the request, with its own 30-second timeout, so a visitor who closes the tab does not cancel the fetch for the others waiting on it or leave a half-built answer behind. The request's own context only bounds how long that caller waits.
- **A failure is never stored.** A fetch that returns an error stores nothing; a stale value stays and is served. A fetch that returns a `Partial` value (a rate-limited GitHub, a repository owner's name GitHub did not give, one failed pypistats call, a conda-forge or Simple API outage) is served to the waiting requests with `Cache-Control: public, max-age=60`, but it is not stored and never replaces a stale value. With nothing cached, the next request asks the upstream again.
- **A failed key waits before it asks again.** After a build of a key fails, returns `Partial` or panics, requests that find its stale value serve it without asking the upstream for 30 seconds. Each further failure in a row doubles the wait, up to 5 minutes, and a build that succeeds ends it. So a down or rate-limited upstream gets one call per key per interval instead of one per stale hit. A request with nothing cached still asks, since it has nothing to serve. The record is kept in memory only, so a restart forgets it.
- **`RefetchStale()`** makes `Load` try a fresh build before answering. If the build fails or the key is waiting after a failed build, `Load` can return the stale row. On a package page miss, `PackageHandler.Get` uses this option for `raw:{name}` and checks the returned freshness before writing `pkg:{name}`.

`pkg:{name}` and its rollout variants have their own stale path in `PackageHandler.Get`, built on `cache.RefreshInBackground`, which shares the same per-key build group and the same wait after a failed build. A page built in Simple mode from a stale index or JSON fallback is not stored as a fresh page, and a background refresh that meets one counts as failed.

Endpoints that do **not** use stale-while-revalidate: docs (indefinite TTL — keyed by version, so a version's docs never change) and diff (also keyed by two versions; stored only when every section answered).

## Invalidating the cache

The **Invalidate Cache** workflow deletes rows by key prefix from `pypx.db` and then sends `SIGHUP` to the `api` container, which clears the memory tier (`docker compose kill -s HUP api`). Rows are rebuilt on the next request.

After clearing the origin, the workflow purges the Cloudflare route families that the key pattern can affect. A `pkg:` purge (including `pkg:requests`) purges `/api/packages/` at the edge, covering all package-name spellings, `.txt` URLs and query-string variants. A `popular:` purge (including `popular:12`) purges `/api/popular` with all query-string variants. `%` purges both families, not the entire zone. Origin-only keys such as `stats:` do not contact Cloudflare. The SQLite purge still uses the submitted key pattern, not the broader route family.

Set up the [zone-scoped token and zone ID](../cloudflare-setup.md#invalidate-cache-workflow-setup) before invalidating an edge-cached family. If either setting is missing, the workflow stops before changing the origin. If Cloudflare fails after the origin purge, the workflow fails rather than reporting that both caches were cleared.

## Cache Key Naming

In every key, `{name}` is the PEP 503 normalized package name (lowercase, runs of `-`, `_` and `.` collapsed to `-`).

| Pattern | Example | TTL |
|---|---|---|
| `raw:{name}` | `raw:requests` | 1 hour |
| `simple:{name}` | `simple:requests` | 1 hour (shared by project status, release file links and, in compare and simple modes, release history) |
| `pkg:{name}` | `pkg:requests` | 1 hour |
| `pkg:{compare or simple}:{name}` | `pkg:simple:requests` | 1 hour |
| `stats:{name}:{period}` | `stats:requests:4w` | 24 hours |
| `changelog:{name}` | `changelog:requests` | 7 days |
| `changelog:{name}:http` | `changelog:requests:http` | 7 days ([forge read validators and snapshots](changelog.md#cache)) |
| `security:v2:{name}:{version}` | `security:v2:requests:2.32.3` | 24 hours |
| `extras:{name}` | `extras:requests` | 24 hours |
| `docs:v{ExtractorVersion}:{name}:{version}` | `docs:v4:requests:2.31.0` | Indefinite (0 = no expiry) |
| `docs-err:v{ExtractorVersion}:{name}:{version}` | `docs-err:v4:requests:2.31.0` | 5 minutes |
| `typed:{name}:{version}` | `typed:requests:2.31.0` | Indefinite; written only when the wheel was read |
| `diff:` / `diffjson:` | | Indefinite; written only when every section answered |
| `popular:{limit}` | `popular:12` | 6 hours |

## HTTP Cache-Control Headers

The API also sets `Cache-Control` headers on responses. Browsers follow them, and so does the Cloudflare cache rule for the package page and the popular list, which holds an answer at the edge for the time in its header. For the endpoints that use `cache.Load`, the header follows the freshness of what was served: a client may keep a fresh, complete answer for the full TTL, and a stale or partial one for a minute, so the browser asks again once the refresh has landed. The package page (`/api/packages/{name}`) follows the same rule: an hour for a fresh copy and a minute for a stale page served while it is rebuilt. On a miss, a page built from stale PyPI metadata is also sent for a minute and not stored. Its text twin and the versions and dependencies routes also send an hour for a fresh raw PyPI row and a minute for a stale one. With `PYPX_RELEASES_SOURCE=simple`, a package page built from a stale Simple index or the JSON fallback is sent for a minute and not stored. The text twin, versions, summary and compare routes also send a minute when they read release history from a stale Simple index or the JSON fallback.

| Endpoint | Fresh | Stale or partial |
|---|---|---|
| Package page (JSON and `.txt`), versions, dependencies | `public, max-age=3600` (1 hour) | `public, max-age=60` |
| Release file links | `public, max-age=3600` (1 hour) | `public, max-age=60`, while the Simple index is rebuilt |
| Stats | `public, max-age=86400` (24 hours) | `public, max-age=60` |
| Security, extras | `public, max-age=86400` (24 hours) | `public, max-age=60` |
| Changelog | `public, max-age=604800` (7 days) | `public, max-age=60` |
| Popular | `public, max-age=21600` (6 hours) | `public, max-age=60` |
| Diff | `public, max-age=31536000, immutable` (1 year, versioned) | `public, max-age=300`, when a section failed and the diff was not stored |
| Search | `public, max-age=300` (5 minutes) | |
| Docs (`/docs`, `/docs/status`, `/docs.txt`, `/docs/{symbol}`, `/symbols.txt`) | `public, max-age=3600` (1 hour; the URLs name no version, so they follow the latest release) | |

When every pypistats call fails and no value is cached, the stats endpoints answer `502` with `Cache-Control: no-store`, so the page can say the numbers are unavailable instead of drawing empty charts.

With the cache rules in `docs/cloudflare-setup.md`, Cloudflare serves repeat requests for the package page (`/api/packages/{name}` and `/api/packages/{name}.txt`) and `/api/popular` from its edge for the time in the API's header, 1 hour and 6 hours when fresh (`cf-cache-status: HIT`), so the Go API is not hit for them. Without those rules every response is `DYNAMIC`, because Cloudflare does not cache JSON by default. The routes under a package, search, HTML pages and error responses are not cached at the edge. HTML pages must stay that way: each carries a script nonce that is new for every response, so a page held at the edge would hand every visitor the same nonce (see [frontend.md](frontend.md#content-security-policy)).

## Two-Database Setup

The cache (`pypx.db`) and search index (`pypx.db-search`) are separate SQLite files. This separation:
- Prevents the large FTS5 index from slowing down cache lookups
- Allows different write patterns (cache: frequent small writes; search: bulk batch writes every 6 hours)
- Makes it easy to wipe and rebuild the search index without touching the cache

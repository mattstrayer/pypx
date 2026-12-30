# System Overview

pypx is four cooperating services behind a Caddy reverse proxy, with Cloudflare sitting at the edge.

## Service Map

```mermaid
graph LR
    Browser -->|HTTPS| CF[Cloudflare Edge]
    CF -->|Cache miss| Caddy

    subgraph VPS ["DigitalOcean Droplet"]
        Caddy -->|"/api/*"| API["Go API\n:8080\n(+ goopy worker processes)"]
        Caddy -->|"/*"| Nuxt["Nuxt SSR\n:3000"]
        API -->|SQLite files| DB[("SQLite\npypx.db\npypx.db-search")]
    end

    API -->|HTTP| PyPI["pypi.org"]
    API -->|HTTP| Stats["pypistats.org"]
    API -->|HTTP| GH["api.github.com"]
    API -->|HTTP| GL["gitlab.com/api/v4"]
    API -->|HTTP| OSV["api.osv.dev"]
    API -->|HTTP| Conda["conda.anaconda.org"]
    API -->|HTTP| Hugo["hugovk.dev"]
```

## Service Roles

### Caddy
The public entry point. Handles TLS termination (a certificate from Caddy's internal CA; Cloudflare connects in Full mode). Routes `/api/*` requests to the Go API and all other requests to Nuxt. Adds security headers (`X-Content-Type-Options`, `Referrer-Policy`, `Strict-Transport-Security`, `Cross-Origin-Opener-Policy`, and a `Content-Security-Policy` that loads nothing on the API routes). Trusts Cloudflare proxy IPs and passes the visitor's address to the API as `X-Real-IP`.

### Go API (`:8080`)
The data layer. It:
- Fetches from multiple external APIs (PyPI, pypistats, GitHub, GitLab, OSV, conda-forge)
- Enriches raw data (dependency parsing, wheel analysis, Python version extraction, release cadence)
- Caches all results in a two-tier store (memory LRU + SQLite)
- Maintains a full-text search index of 780K+ PyPI packages via a background worker
- Serves JSON to both the Nuxt SSR server and the browser
- Serves plain-text variants for agentic consumers (`/llms.txt`, `*.txt` routes)

### Nuxt SSR (`:3000`)
The presentation layer. It:
- Renders package pages server-side for fast initial loads and SEO
- Fetches critical data (package metadata) blocking on the server
- Hydrates in the browser and fires parallel non-blocking requests for secondary data (changelog, security, docs, extras)
- Serves a Vue 3 SPA after hydration
- Sets each page's `Content-Security-Policy`, with a script nonce that is new for every response (see [frontend.md](frontend.md#content-security-policy))

### goopy (child process)
API doc extraction uses the goopy library, and each extraction runs in a child process of the Go API. Given a package name and version, goopy downloads the wheel from PyPI and parses Python source with a recursive-descent parser to extract modules, classes, functions, docstrings, and type annotations, returning structured JSON. Results are cached indefinitely per version.

Anyone can publish a wheel, so every stage has a bound on its work (see [goopy's limits](../../goopy/README.md#limits)), and a defect in a bound must not take the site down. The API therefore starts its own binary as `pypx-api goopy-worker -memory 448 -cpu 40s -releases-source json -- name version` and reads the encoded docs from the worker's stdout. The worker puts a memory limit and a processor limit on itself before it reads anything, and the API kills it when the 60-second work timeout ends. The memory budget still admits extractions: each holds its weight, at least 16 MiB, until its worker ends. The worker receives no environment other than proxy and certificate settings, so no token of the API reaches it.

| How the worker ended | What the API stores | What a visitor sees |
|---|---|---|
| Docs written | The docs, indefinitely | The docs |
| Memory or processor limit reached, killed by a signal, or wrote more than any docs | A `too_large` result, indefinitely | "This release is too large for pypx to read." |
| Failed, crashed (stack overflow, panic) or did not finish in 60 seconds | A `docs-err` row for 5 minutes | An error. Repeats are refused until the row expires, without starting a worker |
| PyPI has no such release | Nothing | Not found |

A worker adds about 0.15 to 0.3 seconds to an extraction that is not cached. A cached release never starts one. The memory limit is `RLIMIT_DATA` on Linux. macOS refuses that limit, so the worker also stops itself when its memory nears the limit, which holds on both. The processor limit is `RLIMIT_CPU`, which macOS does not enforce, so it holds on Linux only, as does the kernel's preference for ending a worker before the API.

### SQLite
Two separate database files:
- `pypx.db` — the TTL cache store (all API response caching)
- `pypx.db-search` — the FTS5 full-text search index (package names, summaries, keywords, download counts)

Both run with WAL mode enabled for concurrent read performance.

## Full Request Flow

### Search request

```mermaid
sequenceDiagram
    participant B as Browser
    participant CF as Cloudflare
    participant C as Caddy
    participant API as Go API
    participant FTS as SQLite FTS5

    B->>CF: GET /api/search?q=requests
    CF->>C: Cache miss — forward request
    C->>API: GET /api/search?q=requests
    API->>FTS: Search("requests", limit=20)
    FTS-->>API: Ranked results (name, summary, downloads)
    API-->>C: JSON response + Cache-Control: 5min
    C-->>CF: Response
    CF-->>B: Response (cached for next 5min)
```

### Package page request

```mermaid
sequenceDiagram
    participant B as Browser
    participant CF as Cloudflare
    participant C as Caddy
    participant Nuxt as Nuxt SSR
    participant API as Go API
    participant Cache as SQLite Cache
    participant PyPI as pypi.org

    B->>CF: GET /packages/requests
    CF->>C: Forward (no cache for HTML)
    C->>Nuxt: GET /packages/requests
    Nuxt->>API: GET /api/packages/requests (server-side)
    API->>Cache: lookup "pkg:requests"
    alt Cache hit (fresh)
        Cache-->>API: Cached JSON
    else Cache miss or stale
        API->>PyPI: GET /pypi/requests/json
        PyPI-->>API: Raw package data
        API->>API: Enrich (deps, wheels, platforms, cadence)
        API->>Cache: Store "pkg:requests" (TTL: 1hr)
        Note over API: If stale: return stale immediately,<br/>refresh in background goroutine
    end
    API-->>Nuxt: Enriched JSON
    Nuxt-->>B: Server-rendered HTML

    Note over B: Hydration complete — parallel client-side requests fire
    par
        B->>API: GET /api/packages/requests/changelog
    and
        B->>API: GET /api/packages/requests/security
    and
        B->>API: GET /api/packages/requests/extras
    end
    API-->>B: Changelog HTML (cached 7d)
    API-->>B: CVE data (cached 24h)
    API-->>B: Extras data (cached 24h)
```

## Memory Limits (Docker Compose)

| Service | Memory limit |
|---|---|
| Caddy | 128 MB |
| Go API | 512 MB |
| Nuxt SSR | 256 MB |

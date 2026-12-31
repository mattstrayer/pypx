# Search

pypx search is powered by SQLite FTS5 — a full-text search virtual table with porter stemming and unicode normalization. The index covers every package on PyPI (about 980K names) and is kept fresh by a background worker.

**Source:** `api/internal/search/index.go`, `api/internal/worker/background.go`

## Index Schema

One database file (`pypx.db-search`) holds a data table and two FTS5 tables:

```sql
-- Authoritative data store
CREATE TABLE packages_meta (
    id        INTEGER PRIMARY KEY,   -- the rowid of both FTS tables
    name      TEXT NOT NULL,         -- as PyPI registers it, e.g. pydantic_core
    name_norm TEXT NOT NULL,         -- PEP 503 form, e.g. pydantic-core
    summary   TEXT,
    keywords  TEXT,
    downloads INTEGER,
    details_at INTEGER               -- unix seconds the summary was last read from PyPI; 0 = never
);  -- summary, keywords, downloads and details_at are NOT NULL, defaulting to '' or 0
CREATE UNIQUE INDEX idx_meta_name_norm ON packages_meta(name_norm);
CREATE INDEX idx_meta_downloads ON packages_meta(downloads DESC) WHERE downloads > 0;

-- Every package, for finding names and descriptions
CREATE VIRTUAL TABLE packages_fts USING fts5(
    name, summary, keywords,
    tokenize='porter unicode61',
    prefix='1 2 3'
);

-- Only packages with downloads > 0 (about 15K rows), for ranking
CREATE VIRTUAL TABLE popular_fts USING fts5(
    name, summary, keywords,
    tokenize='porter unicode61'
);
```

Both FTS tables use `packages_meta.id` as their rowid, so a package is updated or deleted in all three tables by rowid, without scanning an FTS table.

`name_norm` is the name lowercased with each run of `-`, `_` and `.` replaced by one `-` ([PEP 503](https://peps.python.org/pep-0503/)). The unique index makes name lookups an index seek and lets two spellings of one project share a row.

`prefix='1 2 3'` gives `packages_fts` its own index of one-, two- and three-character prefixes, which is what lets a query for `p` read five rows instead of walking the 150K names that start with `p`.

Changing either `CREATE VIRTUAL TABLE` statement requires bumping `ftsSchemaVersion` in `index.go`. At startup `NewIndex` rebuilds both FTS tables from `packages_meta` when the stored version differs or the row counts disagree, and converts a database from the earlier schema (which keyed rows by exact name) in the same step. Production runs the same open in a separate database preparation container (`pypx-api prepare-databases search`) after stopping the previous API and saving its index, and before starting the API health window. The API still checks the index when it starts, so standalone starts can convert a legacy index too.

## Search Flow

```mermaid
sequenceDiagram
    participant Client
    participant Handler as SearchHandler
    participant Idx as search.Index

    Client->>Handler: GET /api/search?q=http+client&limit=5
    Handler->>Idx: Search(request ctx, "http client", 5)
    Idx->>Idx: 1. exact name — packages_meta WHERE name_norm = 'http-client'
    Idx->>Idx: 2. popular_fts MATCH '"http client"*'\nORDER BY downloads DESC LIMIT 5
    Idx->>Idx: 3. only if still short: packages_fts MATCH ...\nno ORDER BY, LIMIT 5
    Idx-->>Handler: up to 5 rows, no repeats
    Handler-->>Client: JSON array of {name, summary, downloads}
```

### Query sanitization

FTS5 has special operators (`OR`, `AND`, `NOT`, `NEAR`, `"phrase"`) that can cause syntax errors or unexpected behavior when typed by users. `sanitizeFTSQuery` strips these before the query is built:
- Removes `OR`, `AND`, `NOT`, `NEAR` keywords
- Removes quote characters
- Wraps the rest as a phrase and appends `*` for prefix matching (so "req" matches "requests")

### Query limits

The handler rejects a query over 100 bytes or 8 words with `400`. FTS5 runs every word of the query over the whole index, so a 7 KB query of one common word kept SQLite busy for seconds. The query runs with the request's context, so a client that disconnects, or the 30-second route timeout, stops SQLite instead of leaving the query running. `Index.Search` also caps `limit` at 100 itself, matching the handler, so no caller can make one request read an unbounded number of rows.

### Ranking

Results come from three steps, in this order, and a package appears once:
1. **Exact name** — the package whose normalized name equals the query (`Flask`, `flask` and `typing_extensions` all find their package), found by an indexed lookup.
2. **Popular matches** — `popular_fts` holds only the packages with downloads, so ordering its matches by `downloads DESC` sorts thousands of rows instead of everything.
3. **Fill** — if fewer than `limit` rows were found, `packages_fts` supplies the rest in index order. No `ORDER BY`, so SQLite stops at `LIMIT`.

A package without downloads is therefore never ranked above one with downloads, and the cost of a query no longer grows with how many names match. Before this split, a one-letter query joined and sorted 80K–150K matches (about 340 ms for `p` on the 980K-name index); it now takes a few milliseconds.

Matching covers the name, summary and keywords, so a description search finds packages whose summary was read (see below).

## Background Worker

The worker runs a round of three sync steps on startup and every **6 hours** thereafter, one step after another in a single goroutine, so rounds never overlap. A step that fails runs again after 30 seconds, then 60, and so on, up to 5 attempts; a step that keeps failing is given up on so the later steps still run, and the next round tries again.

On shutdown the round ends before the next batch is written. Cancelling the request alone would not stop it: over HTTP/2 a cancelled response still yields the up to 4 MB of gzip the transport had buffered, several hundred thousand names, so the index and downloads steps check for shutdown before every batch. The summary step stops sending requests and writes the summaries it already fetched, at most one batch of 100. An index sync stopped this way skips the removal of departed packages, which needs a complete listing.

```mermaid
sequenceDiagram
    participant W as Worker
    participant Simple as pypi.org/simple
    participant Hugo as hugovk.dev
    participant PyPI as pypi.org/pypi
    participant Idx as search.Index

    Note over W: One round at startup, then every 6 hours

    W->>Simple: SyncIndex: GET /simple/?format=application/vnd.pypi.simple.v1+json
    Simple-->>W: {projects: [{name}, ...]} — about 980K entries
    loop Batches of 5,000
        W->>Idx: UpsertBatch(names)
    end
    W->>Idx: PruneAbsent(names in the listing)

    W->>Hugo: SyncDownloads: GET /top-pypi-packages-30-days.min.json
    Hugo-->>W: [{name, download_count}, ...] top 15,000 packages
    loop Batches of 5,000
        W->>Idx: UpdateDownloadsBatch(name→downloads)
    end

    W->>Idx: SyncTopSummaries: StaleDetails(top 15,000)
    loop 5 requests per second
        W->>PyPI: GET /pypi/{name}/json
        PyPI-->>W: summary, keywords
    end
    W->>Idx: UpdateDetailsBatch (100 at a time)
```

### SyncIndex

Fetches the full PyPI Simple API JSON (a single large response containing every package name). Upserts the names into `packages_meta` and both FTS tables with `INSERT OR IGNORE` — an existing name keeps its downloads and summary. Processes in batches of 5,000 with transactions for atomicity and performance.

After a complete read it removes the packages whose names are no longer listed (projects PyPI deleted). Two guards stop a bad listing from emptying the index: nothing is removed if the listing holds fewer than 90% as many names as the index, or if the removal would take more than 10% of the index (at least 10 names are always allowed). Either refusal is logged and the index is left as it was. A response that fails to decode part-way never reaches the removal step.

### SyncDownloads

Fetches the top-packages dataset from hugovk.dev (15,000 rows) and sets `downloads` for the packages in it, matching on `name_norm`. The dataset lists normalized names (`pydantic-core`) while PyPI registers many projects with `_` or `.` (`pydantic_core`, `ruamel.yaml`, `zope.interface`); matching exact or case-insensitive names missed those, so they ranked as if nobody downloaded them. The log line reports how many rows matched.

A package whose downloads become non-zero joins `popular_fts`; one whose downloads return to zero leaves it.

### SyncTopSummaries

The simple index carries names only. This step reads each of the 15,000 most downloaded packages' summary and keywords from `pypi.org/pypi/{name}/json` and writes them with `UpdateDetailsBatch`, so a search for "dataframe" or "web framework" finds packages by description and result rows are not blank.

- **Rate:** 5 requests per second, at most 4 in flight. The first run takes about an hour; PyPI sees the same load as a visitor browsing five packages a second.
- **Resumable:** each package read is stamped (`details_at`), and a run reads only packages never read or read more than 7 days ago. A restart continues where the last run stopped.
- **Polite:** four failures in a row stop the run and return an error, so the round's retry waits (30 seconds, then longer) before resuming. The PyPI client's circuit breaker, which opens after five failures, is shared with page requests.

Packages outside the top 15,000 gain a summary when someone opens their page: after each successful PyPI fetch the package handler writes the summary and keywords with `UpsertDetails`, which also adds the package to the index if the sync has not yet. It skips the write when nothing changed and the package was read in the last 24 hours. Stored text is cut to 512 bytes.

### Why separate syncs?

The Simple API gives us names but no download counts or descriptions. The hugovk dataset gives us download counts but only for the top 15,000 packages. Separating them means:
- New packages appear in search immediately (from Simple API)
- Popular packages have good ranking signals (from hugovk)
- Popular packages are findable by description (from the summary backfill)
- Obscure packages still appear in search, just with `downloads = 0`

## Popular Packages

`GET /api/popular` calls `index.TopByDownloads(limit)`, which queries `packages_meta` ordered by downloads descending. This is what populates the landing page's trending packages list. Cached for 1 hour; the summary backfill clears those cached responses as it writes.

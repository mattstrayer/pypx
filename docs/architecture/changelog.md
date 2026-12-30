# Changelog

pypx renders changelogs by fetching from multiple possible sources and returning the first non-empty result by priority. The system is designed to work across the wide variety of how Python packages publish their changes.

**Source:** `api/internal/changelog/`, `api/internal/github/`, `api/internal/gitlab/`

## Source Registry Pattern

The registry runs sources in stages. Sources within a stage run concurrently; a later stage runs only when every earlier stage produced no entries, so the one source that costs a request per tag is kept for last.

```mermaid
graph TD
    CH["ChangelogHandler.Get()"]
    CH --> R["Registry.Fetch(ctx)"]

    subgraph Stage1 ["Stage 1 (run in parallel)"]
        S1["GitHub Releases\npriority: 1"]
        S2["GitHub CHANGELOG file\npriority: 2"]
    end

    subgraph Stage2 ["Stage 2 (only if stage 1 found nothing)"]
        S3["GitHub Tags\npriority: 3"]
    end

    R --> S1 & S2
    S1 & S2 -->|"nothing found"| S3

    S1 & S2 & S3 -->|"results"| Select["Select first non-empty result\nby ascending priority number"]
    Select --> Render["Render entries to HTML\n(goldmark + Chroma highlighting)"]
    Render --> Cache["Cache 7 days\n(key: changelog:{name})\nonly when complete"]
```

GitLab uses the same priority order. On a stale refresh whose previous winner was releases, the handler checks releases first and starts the file lookup only if releases don't win again. This avoids a speculative file request that may not have a saved validator.

## Source Interface

Every source implements a common interface:

```go
type Source interface {
    Name() string
    Fetch(ctx context.Context) ([]Entry, error)
}

type Entry struct {
    Version     string
    TagName     string
    Title       string
    Body        string
    BodyHTML    string
    PublishedAt string
    URL         string
}
```

Within a stage the registry starts every source in its own goroutine (`safego.Go`) and resolves the winner as results arrive. A source is returned only once every higher-priority source has finished with no entries; the lower-priority sources still running are then cancelled, which also saves rate-limit budget. A source that panics counts as a failed source.

A source returns an error only when it could not find out, not when there was nothing to find. A rate limit, a 5xx, or a cancelled context is an error; a repository without releases is an empty result. If only some tag comparisons fail, the successful pairs are available on a cold miss, but they are incomplete and cannot replace a cached changelog.

## Incomplete results

`Result.Incomplete` is true when the winner or a higher-priority source returned an error, or when nothing won and a source failed or the context ended. The handler serves an incomplete result but does not store it, and marks it `Cache-Control: public, max-age=60`, so a GitHub rate limit or a closed browser tab cannot leave a "no changelog" answer cached for seven days.

### Limits

Any package can point at a repository with a very large changelog or very long release notes, so the response is bounded:

- A changelog file over 2 MiB is not read; its source is dropped (`changelog.ErrFileTooLarge`) instead of truncated, because a cut file ends mid-entry. The file stays over the cap however often it is read, so this is a settled "no usable file": the answer is not incomplete and is cached like any other.
- At most 200 entries are kept (the newest first), each body is cut to 32 KiB, and entries stop once their bodies together pass 2 MiB.

## Source Implementations

### GitHub Releases (`github.ReleasesSource`)
Fetches `GET /repos/{owner}/{repo}/releases`. Maps each GitHub release to an `Entry` using the release tag as version, `published_at` as date, and the release body (markdown) as content. Most actively maintained packages use this.

### GitHub File (`github.FileSource`)
Lists the repo root once with `GET /repos/{owner}/{repo}/contents`, matches the candidate names (`CHANGELOG.md`, `CHANGES.rst`, `HISTORY.md`, and so on) against the listing without regard to case, and reads the one file that matches with `GET /repos/{owner}/{repo}/contents/{name}`. That is two requests however many names are candidates. The content is parsed into versioned entries using the changelog parser.

### GitHub Tags (`github.TagsSource`)
Fetches the tag list, then one compare request per adjacent pair of tags to collect commit messages, as a fallback for packages that tag releases but don't write release notes. Only the newest 10 pairs are compared, and the source runs only when releases and the changelog file found nothing. A rate limit ends the run at once.

### GitLab equivalents
`gitlab.ReleasesSource`, `gitlab.FileSource`, and `gitlab.TagsSource` use the GitLab API when the package links to `gitlab.com`. File discovery lists the default branch's root with `GET /projects/{id}/repository/tree` (up to 100 entries per page), matches blob names case-insensitively in candidate order, and reads only the matching file. A typical root with no changelog takes one listing request instead of 12 filename probes; one with a match takes a listing and one raw read. If the root spans several pages, the client continues until it can settle the highest-priority candidate, up to 10 pages. An unresolved listing at that limit is incomplete, not a cached absence.

## Changelog File Parser

The file parser (`changelog/parser.go`) handles `CHANGELOG.md` and similar files. It uses regex to identify version headers in common formats:

```
## [2.31.0] - 2023-05-22      (Keep a Changelog format)
## 2.31.0 (2023-05-22)        (common informal format)
# Version 2.31.0              (RST-style heading)
```

Each matched header starts a new `Entry`. The content between headers becomes the entry body.

## Rendering

Entries are rendered from markdown to HTML using [goldmark](https://github.com/yuin/goldmark) with [Chroma](https://github.com/alecthomas/chroma) syntax highlighting. The rendered HTML is what gets stored in the cache and returned to the frontend.

RST (reStructuredText) descriptions are detected when the PyPI package's `description_content_type` is absent or `text/x-rst`, and rendered appropriately.

## How the Repository URL is Found

The handler inspects the PyPI package's `project_urls` map for keys like `Source`, `Repository`, `Homepage`, `Code`, `GitHub`, and `GitLab`. The first URL matching `github.com/{owner}/{repo}` or `gitlab.com/{owner}/{repo}` is used.

```mermaid
graph LR
    PkgMeta["PyPI project_urls"] --> Parse["Parse for github.com or gitlab.com URL"]
    Parse -->|"github.com/owner/repo"| GH["Use GitHub sources"]
    Parse -->|"gitlab.com/owner/repo"| GL["Use GitLab sources"]
    Parse -->|"No match"| Empty["Return empty changelog"]
```

## GitHub rate limits

GitHub signals a spent limit with `429`, or with `403` and `X-RateLimit-Remaining: 0` or `Retry-After`. The client returns `github.ErrRateLimited` for these and then makes no requests until the reset time GitHub named (one minute when it named none, one hour at most). A `403` without those headers is an ordinary refusal, such as a blocked repository, and still means "nothing here".

## Cache

Changelog results are cached for **7 days** under `changelog:{name}`. A row past its TTL is served stale and refreshed in the background (see [Caching](caching.md)). Concurrent builds for one package share one build, and a closed tab cannot cancel it. An incomplete build does not replace the stale row.

A complete build also stores available `ETag` and `Last-Modified` values and bounded, decoded copies of their corresponding reads in `changelog:{name}:http`. These include releases, tree or contents listings, raw files, tags, and comparisons; the validators are never sent to API consumers. The next stale refresh sends `If-None-Match` and/or `If-Modified-Since` on the matching reads. A `304 Not Modified` reuses that read's saved value, while a `200 OK` supplies new data and validators. If everything is unchanged, the same changelog is kept and its TTL is renewed. Old rows and responses without usable validators refresh unconditionally until validators are available. Purging the `changelog:` prefix removes both rows.

GitHub [does not charge a `304` against the primary rate limit](https://docs.github.com/en/rest/using-the-rest-api/best-practices-for-using-the-rest-api#use-conditional-requests-if-appropriate) when the request is correctly authenticated with an `Authorization` header. This is not a guarantee for anonymous requests, endpoints that return no validators, or requests that return changed data. GitLab revalidation reduces repeated response transfers where the API supplies validators; it makes no quota guarantee.

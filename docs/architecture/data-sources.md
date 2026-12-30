# Data Sources

pypx pulls from seven external services. None require user authentication — GitHub and GitLab tokens are optional rate-limit boosters.

## Map of Sources

```mermaid
graph LR
    API["Go API"]

    API -->|"package metadata"| PyPI["pypi.org\n/pypi/{name}/json"]
    API -->|"package names, project status, releases"| PyPISimple["pypi.org/simple\n(JSON format)"]
    API -->|"download stats"| Stats["pypistats.org\n/api/packages/{name}/..."]
    API -->|"releases, tags, files, repo info"| GH["api.github.com"]
    API -->|"releases, tags, files"| GL["gitlab.com/api/v4"]
    API -->|"CVE/vulnerability data"| OSV["api.osv.dev\n/v1/query"]
    API -->|"conda-forge availability"| Conda["conda.anaconda.org\n/conda-forge/..."]
    API -->|"top 30-day packages"| Hugo["hugovk.dev\n/top-pypi-packages/..."]
```

## Source Details

### PyPI JSON API
**URL:** `https://pypi.org/pypi/{name}/json`  
**Used by:** Package handler, changelog handler, extras handler, docs handler, background worker (`SyncTopSummaries` reads the summary and keywords of the top 15,000 packages at 5 requests per second)  
**Provides:**
- `info` — name, version, summary, description, license, classifiers, requires_python, requires_dist, homepage, project URLs
- `releases` — legacy file lists, still used by default and as a fallback during the Simple API rollout
- `urls` — latest version's distribution files

**Rate limit:** None documented. pypx caches responses for 1 hour to be a good citizen.  
**Timeout:** 15 seconds  
**Auth:** None

---

### PyPI Simple API (JSON)
**URL:** `https://pypi.org/simple/?format=application/vnd.pypi.simple.v1+json`  
**Used by:** Background worker (`worker/background.go`)  
**Provides:** Full list of all package names (about 980K) in a single JSON response  
**Rate limit:** None documented. pypx fetches this once every 6 hours.  
**Timeout:** 120 seconds (large payload)  
**Auth:** None

The per-project index, `https://pypi.org/simple/{name}/` with `Accept: application/vnd.pypi.simple.v1+json`, is cached once and read by the extras handler for the PEP 792 `project-status` (`active`, `archived`, `deprecated`, `quarantined`) and by the release file links endpoint for PEP 658 metadata and PEP 740 provenance links. The JSON API carries no status, and answers 404 for a quarantined project. The `compare` and `simple` modes also read PEP 700 version lists, files, sizes, upload times and yanks from the per-project index. See [pypi-simple-api-migration.md](pypi-simple-api-migration.md).

---

### pypistats.org
**URL:** `https://pypistats.org/api/packages/{name}/{type}`  
**Used by:** Stats handler  
**Types:**
- `overall` — total downloads (all Python versions, all systems)
- `python_minor` — downloads grouped by Python version (3.9, 3.10, 3.11, …)
- `system` — downloads grouped by OS (Linux, Windows, macOS, null)

**Response:** Array of `{ date, category, downloads }` data points  
**Rate limit:** None documented. pypx caches per-package stats for 24 hours.  
**Timeout:** 15 seconds  
**Auth:** None

---

### GitHub API
**URL:** `https://api.github.com`  
**Used by:** Changelog and extras handlers  
**Provides:**
- `GET /repos/{owner}/{repo}/releases` — release notes (title, tag, markdown body, published_at)
- `GET /repos/{owner}/{repo}/tags` — tag list (name, commit SHA)
- `GET /repos/{owner}/{repo}/contents` — root listing, to find the changelog file's actual name
- `GET /repos/{owner}/{repo}/contents/{path}` — raw file contents (for CHANGELOG.md)
- `GET /repos/{owner}/{repo}` — repo metadata (stars, forks, open issues, last push)
- `GET /orgs/{login}` or `GET /users/{login}` — the owner's display name. When GitHub does not give it (an error or a rate limit), the name is left empty and the extras answer is not stored, so the next request asks again.
- `GET /repos/{owner}/{repo}/compare/{base}...{head}` — commit comparison

**Rate limit:** 60 req/hr unauthenticated, 5,000 req/hr with token. A spent limit (`429`, or `403` with no requests left) is reported as an error, not as "no data", and pauses the client until the reset time GitHub names.  
**Timeout:** 15 seconds  
**Auth:** Optional `GITHUB_TOKEN` env var → `Authorization: Bearer {token}` header

**How the repo URL is found:** The PyPI package's `project_urls` field is parsed for GitHub URLs. If found, the owner/repo is extracted for API calls.

---

### GitLab API
**URL:** `https://gitlab.com/api/v4`  
**Used by:** Changelog handler (fallback when package is GitLab-hosted)  
**Provides:**
- Project releases list
- Raw file contents
- Tag list

**Rate limit:** Varies by GitLab plan  
**Timeout:** 15 seconds  
**Auth:** Optional `GITLAB_TOKEN` env var

---

### OSV (Open Source Vulnerabilities)
**URL:** `https://api.osv.dev/v1/query`  
**Used by:** Security handler  
**Provides:** Security advisories (GHSA, PYSEC, CVE ids merged per issue), severity levels, affected version ranges, references  
**Request:** POST with `{ package: { name, ecosystem: "PyPI" }, version }`. Always sent with the version being shown; without it OSV answers for every release ever published.  
**Response:** `{ vulns: [{ id, summary, details, severity[], affected[{ versions[] }], references[] }] }`  
**Rate limit:** None documented. pypx caches per-package results for 24 hours.  
**Auth:** None

---

### conda-forge
**URL:** `https://conda.anaconda.org/conda-forge/`  
**Used by:** Extras handler  
**Provides:** Whether a package is available on conda-forge and at what version  
**Rate limit:** None documented. pypx caches results for 24 hours.  
**Auth:** None

---

### hugovk.dev (Top PyPI Packages)
**URL:** `https://hugovk.dev/top-pypi-packages/top-pypi-packages-30-days.min.json`  
**Used by:** Background worker (`worker/background.go` → `SyncDownloads`)  
**Provides:** Ranked list of top packages by 30-day download count  
**Fetched:** Once every 6 hours (alongside the PyPI Simple index sync)  
**Purpose:** Populates download counts for the top 15,000 packages in the FTS5 search index so search results can be ranked by popularity  
**Auth:** None

## Timeout Policy

All external HTTP clients use a **15-second timeout** by default. The background worker uses a longer timeout for the large Simple API payload. goopy uses its own HTTP client with timeouts set per wheel download size.

## Failure Handling

When an external source fails (timeout, 5xx, network error), the handler:
1. Returns an error response if no cached value exists
2. Returns the stale cached value if one exists (stale-while-revalidate), and does not ask that source for the same key again for 30 seconds, doubling to 5 minutes while it keeps failing
3. Logs the error but does not crash

Changelog sources are the exception: the registry fires all sources in parallel and uses the first successful result. If all sources fail, an empty changelog is returned (the UI renders a graceful empty state).

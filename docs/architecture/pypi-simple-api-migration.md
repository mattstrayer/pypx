# Moving off PyPI's `releases` key

PyPI deprecated `releases` in the [project JSON API](https://docs.pypi.org/api/json/). pypx can now read release history from the [project Simple API](https://docs.pypi.org/api/index-api/) (PEP 691 and PEP 700) without changing the package, versions, compare or diff response schemas. The JSON API still supplies `info`, latest release `urls`, `ownership` and metadata for an individual version.

## Readers

| Reader | What it takes from release history |
|---|---|
| Versions tab and `/versions` | Version, size, upload time, distribution type, Python tag, yanked flag and reason |
| Package page, plain text, summary and compare | Release cadence and last-release date, excluding fully yanked releases |
| Diff and versioned security | Whether the version exists |
| Release file links | Whether the version exists and its filenames, joined to the index for PEP 658 metadata and PEP 740 provenance links |
| Docs worker | Versions and files to select the matching stub wheel |

`GET /simple/{normalized-name}/` with `Accept: application/vnd.pypi.simple.v1+json` gives `versions` and flat `files`. pypx takes the published versions, the file list, each file's size, RFC 3339 upload time and PEP 592 yank (a boolean or a reason string) from it. The index does not say which release a file was uploaded to or what kind of distribution it is, so pypx reads both from the distribution filename. While the JSON API still sends `releases`, a file it lists keeps the release, distribution type and Python label PyPI recorded at upload; see below for why. A quarantined project may have an empty Simple index and a 404 JSON metadata response.

## Rollout

Set `PYPX_RELEASES_SOURCE` on the API service:

| Value | Behavior |
|---|---|
| `json` (default) | Serve history from the JSON API without a Simple release lookup. |
| `compare` | Fetch both and continue serving JSON. Log discrepancies for published versions, filenames, file sizes, upload times, distribution types and yanks. |
| `simple` | Serve the Simple history. Use stale Simple data if an index refresh fails, otherwise fall back to JSON if the index cannot be read or mapped. Do not store a newly built page from a stale index or JSON fallback. |

Package read modes keep separate derived page keys (`pkg:`, `pkg:compare:`, `pkg:simple:`). The Simple index is cached as PyPI sends it in `simple:{name}` for one hour with stale-while-revalidate, and its files are placed in releases on each read. The docs worker receives the mode as an argument and opens no database. The project release lookup has a four-second budget and shares the index client's response cap and circuit breaker with the status lookup, independently of the JSON API breaker.

First run `compare` on a deployment, exercise the versions and package routes, and inspect `releases: simple and JSON differ` and `kept the JSON release or type` in the API logs. Expect the Simple index to be smaller on its own, but the transition fetches *both* responses, since the JSON API still provides other required fields and the fallback. Allow for the package edge-cache TTL when switching modes. Once unexpected discrepancies are resolved, run a release on `simple`; revert the setting to `json` if needed. Make `simple` the default and remove `releases` only after that rollout and after deciding how to keep the historical associations and ordering described below.

## Differences found in PyPI responses

- Requests and NumPy have JSON-only releases with no files. They were already hidden on the versions tab and excluded from cadence. In Simple mode they are not treated as published versions for diff or security checks.
- Simple and JSON order files differently. During the rollout pypx retains the previous order where known; the first file is used for the version date and the first wheel is used for the wheel format and stub choice. The Simple-only order is wheel-first, then filename.
- Some old uploads disagree with their filename, and PyPI's record is the only source for them. PyMuPDF filed its 1.14.21 wheels under release 1.14.20; PyMySQL filed its 0.3 eggs under 0.2; NumPy lists `numpy-1.0.1.dev3460.win32-py2.4.exe` under `1.0`; Pillow lists both `3.1.0.rc1` and `3.1.0rc1`. Distribution types were declared by the uploader: setuptools' `0.6c4-1.src.rpm` is recorded as `bdist_egg`, and semver's macOS `.exe` builds as `bdist_wininst`. Python labels were too: the universal Requests 2.0.0 wheel is recorded as `2.7`. While `releases` is sent, the JSON record decides these for each file it lists, and the files' own data still comes from Simple. A file that neither the record nor the filename places triggers fallback, not a silently truncated file list.
- Across the 400 most downloaded projects and 34 older ones, every release list, file, size, upload time and yank agrees with the JSON API this way, and the package and versions responses of 22 of them are byte-identical in both modes. 32 of those projects need the JSON record for some files, and 30 could not be mapped from filenames alone, so removing `releases` needs another source for those associations, such as a recorded table.
- PyPI still lists historical eggs, Windows installers and RPMs. New uploads can only be wheels or sdists, whose filenames carry their version, so a file newer than the cached JSON response is placed by its filename.

## One index for every Simple API feature

The extras endpoint's PEP 792 project status, the release page's PEP 658 metadata and PEP 740 provenance links, and release history in `compare` and `simple` modes all read the same cached `simple:{name}` index. The overview's PyPI ownership roles come from the JSON API's `ownership` key, which has no Simple API equivalent.

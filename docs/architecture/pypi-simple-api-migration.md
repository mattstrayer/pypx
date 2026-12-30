# Moving off PyPI's `releases` key

pypx reads the per-version file lists from the `releases` key of the PyPI JSON API. PyPI's JSON API documentation lists that key among its deprecated keys and says projects should use the Index (Simple) API instead. No removal date is published and `releases` is still served, so this is a migration to schedule, not an outage in progress. This page records what depends on the key and the order to move it.

## What reads `releases` today

| Reader | File | What it takes from each file |
|---|---|---|
| Versions tab and `GetVersions` | `api/internal/handler/packages.go` | filename, size, upload time, package type, yanked flag and reason |
| Release file links | `api/internal/handler/releasefiles.go` | filenames in the requested release, joined to the Simple index for links |
| Release cadence and last-release date | `api/internal/enrichment/cadence.go`, called from `packages.go` | upload time, yanked flag |
| Diff version checks | `api/internal/handler/diff.go` | whether a version exists |
| Stub package picks | `api/internal/handler/docs.go` | the set of version strings and their files |

Everything else from the JSON API stays: `info` (summary, license, `requires_dist`, project URLs), `urls` (files of the latest release), `ownership` and `vulnerabilities` have no Simple API equivalent.

## What the Simple API gives instead

Request `GET /simple/{normalized-name}/` with `Accept: application/vnd.pypi.simple.v1+json` (PEP 691, with the PEP 700 additions). The answer carries:

- `versions`: every version string, so the set of versions no longer needs the file lists.
- `files[]`: `filename`, `url`, `size`, `upload-time`, `requires-python`, `hashes`, `core-metadata`, `provenance` (PEP 740) and `yanked`.
- `project-status` (PEP 792): `active`, `archived`, `deprecated` or `quarantined`. Absent means active.

Differences the adapter has to absorb:

- `yanked` is `false`, `true` or a string. A string means yanked, and the string is the reason. The JSON API splits this into `yanked` and `yanked_reason`.
- There is no `packagetype`. A `.whl` is a `bdist_wheel`; `.tar.gz` and `.zip` are `sdist`.
- There is no `python_version` (the wheel's Python tag) or `md5_digest`. The wheel tag comes from the filename.
- `upload-time` is RFC 3339 with a `Z` suffix and microseconds, the same instant as the JSON API's `upload_time_iso_8601`.
- A quarantined project answers 200 with an empty `files` list, while `/pypi/{name}/json` answers 404.

Measured on three projects, the v1 JSON index is smaller than the JSON API response for the same project: requests 123 KB against 193 KB, numpy 2.9 MB against 3.8 MB, boto3 2.3 MB against 3.4 MB. Moving does not add transfer.

## Order of work

1. **Fetch.** Extend the existing `Client.FetchSimple` model and `simple:{name}` cache with the version and file fields the adapter needs.
2. **Adapter.** Write `simpleToReleases(index) map[string][]ReleaseFile` that produces the structure the existing readers already take, so none of them changes shape. Map `yanked` and `yanked_reason`, infer `packagetype`, and read the wheel tag from the filename.
3. **Prove equivalence.** Record real indexes and JSON responses for a few projects with yanked files, sdist-only releases and many wheels (requests, typed-ast, numpy). Test that the adapter and `releases` agree on version sets, upload times, sizes and yanked reasons, and fix each difference before going on.
4. **Switch behind a setting.** Read the versions from the adapter when `PYPX_RELEASES_SOURCE=simple`, and from `releases` otherwise. Run both on a deployment, log disagreements, and leave the default on `releases` until there are none.
5. **Flip and remove.** Make `simple` the default, and once a release has run on it, delete `Releases` from `PyPIResponse` and the `json` setting.

A failure of the Simple API must not take the page down. Until step 5, readers fall back to `releases` when the index cannot be fetched.

## Done so far

The extras endpoint and release file link endpoint share a cached Simple index. Extras serves PEP 792 `project_status` with a reason if the index provides one. The package page shows archived and deprecated badges and explains quarantined projects, including the reason when available.

The release page links to per-file PEP 740 provenance and PEP 658 metadata when published, using the filename to join the current release list to the Simple index. The overview lists PyPI's JSON API `ownership` roles separately from package contacts.

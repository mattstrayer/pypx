# Deployment

pypx runs as four Docker Compose services behind Caddy, deployed on a DigitalOcean Droplet with Cloudflare in front.

## Infrastructure Overview

```mermaid
graph LR
    User["User Browser"] -->|"HTTPS"| CF["Cloudflare\nEdge Cache + WAF"]
    CF -->|"Cache miss\nHTTPS"| DO["DigitalOcean Droplet"]

    subgraph DO["DigitalOcean Droplet"]
        Caddy["Caddy :80/:443\nTLS termination\nReverse proxy"]
        API["Go API :8080\n512 MB limit\n(+ goopy worker processes)"]
        Nuxt["Nuxt SSR :3000\n256 MB limit"]
        Vol[("Named volumes\ncaddy_data\ncaddy_config\napi_data")]

        Caddy -->|"/api/*"| API
        Caddy -->|"/*"| Nuxt
        API --- Vol
    end
```

## Docker Compose Services

### caddy
```yaml
image: caddy:2-alpine
ports: ["80:80", "443:443"]
memory: 128M
depends_on: [api (healthy), web (healthy)]
```
Handles TLS, routes traffic, adds security headers (the pages' `Content-Security-Policy` comes from the web server; see below). Volumes for certificate persistence (`caddy_data`, `caddy_config`).

Production runs the official image, pinned by digest. On every push to `main` the Docker workflow scans that image and reports fixable high and critical findings in GitHub's Security tab. [`deploy/caddy.trivyignore.yaml`](../../deploy/caddy.trivyignore.yaml) records the findings that do not apply to this setup and why.

### api
```yaml
build: ./api
ports: [8080 (internal)]
memory: 512M
volumes: [api_data:/data]
```
SQLite databases stored in the `api_data` named volume (persists across container restarts/redeploys). The API starts its own binary as a child process for each wheel download and API doc extraction, and the 512 MB limit covers the API and every worker running together (see [goopy worker processes](system-overview.md#goopy-child-process)).

### web
```yaml
build: ./web
ports: [3000 (internal)]
memory: 256M
depends_on: [api (healthy)]
```

### Startup order
```
api (healthy) → [web (healthy), caddy]
```

## Caddy Configuration

```
{$DOMAIN:localhost} {
    tls internal {
        import {$CADDY_ORIGIN_PULLS:origin_pulls_off}
    }

    header {
        X-Content-Type-Options nosniff
        Referrer-Policy strict-origin-when-cross-origin
        Strict-Transport-Security "max-age=31536000; includeSubDomains; preload"
        Cross-Origin-Opener-Policy "same-origin"
        -Server
    }

    @api_routes path /api /api/* /llms.txt
    header @api_routes Content-Security-Policy "default-src 'none'; frame-ancestors 'self' https://buildhop.io https://www.buildhop.io"

    handle /api/*    { reverse_proxy api:8080 { import client_ip } }   # also /api and /llms.txt
    handle           { reverse_proxy web:3000 { import client_ip } }
}
```

Caddy sets no `Content-Security-Policy` on pages. The web server sets it ([`web/server/plugins/content-security-policy.ts`](../../web/server/plugins/content-security-policy.ts)), because the policy carries a script nonce that is new for every response; the hosts it allows are in [`web/app/utils/contentSecurityPolicy.ts`](../../web/app/utils/contentSecurityPolicy.ts). A second policy from Caddy would not loosen it, since a browser enforces every policy it receives, but it would block the nonce-carrying scripts if it lacked the nonce. The API routes answer JSON and plain text, so Caddy gives them a policy that loads nothing and allows the same framing as pages. `scripts/check-caddy-csp.sh` checks both in CI.

Caddy trusts Cloudflare's IP ranges (the full CIDR list is in the Caddyfile global block) and takes the visitor's address from `CF-Connecting-IP` only for connections from them. Each proxied request carries `X-Real-IP` set by Caddy, and the client's own `CF-Connecting-IP` is removed. The API rate-limits on `X-Real-IP`, or on the visitor address the web server forwards for page renders (see `api.md`); the web server reads that address from `X-Real-IP` too.

A DigitalOcean cloud firewall allows ports 80 and 443 from Cloudflare's ranges only. Those ranges do not distinguish zones. With `CADDY_ORIGIN_PULLS=origin_pulls_required` in `/opt/pypx/.env` and the dedicated zone CA from `deploy/origin-pulls/zone-ca.pem` installed, Caddy accepts HTTPS only with a verified zone client certificate. The Origin Pulls workflow (`.github/workflows/origin-pulls.yml`) switches the mode with `deploy/origin-pulls.sh`, checks the site through Cloudflare and on loopback, and switches back off when required mode fails. `deploy/test-origin-pulls.sh` runs that script against the production compose file and Caddyfile with stand-in services, and CI's Caddyfile job runs it. See [Close the origin](../cloudflare-setup.md#close-the-origin) for activation and rollback.

## Cloudflare Configuration

See `docs/cloudflare-setup.md` for the full setup guide. Key settings:

**Cache Rules:**
| URL pattern | Edge TTL | Browser TTL |
|---|---|---|
| `pypx.app/api/packages/{name}` and its `.txt` twin (one path segment), `pypx.app/api/popular` | The API's own `Cache-Control` (1 hour for a fresh package page, 6 hours for a fresh popular list, 1 minute when stale); no `Cache-Control`, or a status of 400 or above, is not cached | Respect origin |
| `pypx.app/llms.txt` | A fixed time of 2 hours or more (the Free plan's shortest) | Respect origin |
| `/api/*` when `Accept` contains `text/` | Bypass (listed after the package rule so it wins) | — |

The other package routes (`/api/packages/{name}/stats`, `/security`, `/changelog`, `/docs` and so on), search, HTML pages and `/_nuxt/*` have no rule: the API's own cache serves the package routes, search and HTML are not cached, and Cloudflare already caches the hashed `/_nuxt/*` files.

**SSL/TLS:** Full mode — Cloudflare encrypts the origin connection but does not validate Caddy's internal server certificate. Zone-level Authenticated Origin Pulls separately lets Caddy authenticate Cloudflare's client connection.

**WAF:** Bot management enabled, DDoS protection on.

## Environment Variables

For production deployment, create a `.env` file at the repo root:

```bash
DOMAIN=pypx.app
GITHUB_TOKEN=ghp_...          # Strongly recommended — avoids 60 req/hr GitHub limit
GITLAB_TOKEN=glpat-...        # Optional
```

All other variables have sensible defaults in `docker-compose.yml`. To stage the release history migration, set `PYPX_RELEASES_SOURCE=compare` or `simple` as described in [the rollout guide](pypi-simple-api-migration.md#rollout). The default is `json`.

## Deploying

```bash
# First deploy
git clone https://github.com/mattstrayer/pypx.git
cd pypx
cp .env.example .env && vim .env
docker compose up -d --build

# Update
git pull
docker compose up -d --build

# View logs
docker compose logs -f api
docker compose logs -f web

# Health check
curl https://pypx.app/api/health
```

### Production deploys

The Deploy workflow does not build images. It resolves the `sha-<short commit>` images that the Docker workflow built, scanned and pushed on `main` for the commit being deployed, and passes their digests to the Droplet as `PYPX_API_IMAGE` and `PYPX_WEB_IMAGE`, which `release.sh` keeps in `/opt/pypx/docker-compose.override.yml`. A commit whose Docker run has not finished, or failed its scan, has no image, and the deploy stops before it touches production. After the images are pinned, the workflow tags them `v<version>`, and tags them `latest` once the release passes its checks.

The workflow copies `release.sh` to `/opt/pypx` first and runs `release.sh --keep-config` there. That saves the compose file and Caddyfile now on the host in `.applied/` when no release has passed yet, and does nothing once one has. A save is a directory holding both files and one rename of `.applied/current`, the file that names it, so a save that stops half way names nothing and is made again. Only then does the workflow copy the release's `docker-compose.yml` and Caddyfile in and run `release.sh v<version>` with the two image references. Without the first save, a first release that failed would roll back to the old images under the new Caddyfile, and an old web image behind it serves pages without a `Content-Security-Policy`, which only the new web server sets. `release.sh`:

1. Stops, changing nothing, when `.applied/images.previous` exists and `docker-compose.override.yml` names images other than the ones recorded with the last release that passed: an earlier rollback could not put the references back, and this release would take the one that failed for the previous release. When the override names the recorded images, the file is what the cleanup after a passed release left behind: the release removes it and goes on. Otherwise writes the release's own files before anything changes: the new and the previous image references as override files, and a directory of copies of the compose file, the Caddyfile and the new image references that becomes the last good config once the release passes. A write that fails, such as on a full disk, stops here, restores the last good compose file and Caddyfile and changes nothing. From here the release's own files move only by rename, which needs no disk space; the index copy of step 6 and its restore still write data with the api stopped, which step 4 reserves room for.
2. Pulls the two images by the references it was given, once, without reading the compose file. One that is missing stops here, as in step 1, and leaves production running as it was.
3. Renames the staged references to `/opt/pypx/docker-compose.override.yml`, which Compose loads after `docker-compose.yml`. From here every Compose command, the one-off containers of the next steps included, runs the release's images whatever image the compose file names: the compose files of the first releases named `:latest`, which the registry has moved on from. The references stay out of the api container's environment (it reads `.env`, not this file), so a release that changes only the web image leaves the api container as it is.
4. Stops here, as in step 1, when `.search-rollback/` already holds a complete copy, which is the index of a release whose rollback did not finish: replacing it could destroy the only index the older api can use, and a release that keeps the api image would start that older api on the converted index. The lines below put it back. While the api image changes, it also checks that the `api_data` volume has room to copy the search index: twice the index plus 50 MiB free (`INDEX_FLOOR_MB` changes the 50). Without room it stops here, as in step 1, and says so.
5. When the API image changes and its `io.pypx.prepare-databases` label is `2`, runs `pypx-api prepare-databases cache` from it in a one-off container under the API user, with the service's volume and resource limits, while the previous api still serves. It runs the new release's cache database migrations without starting the server or its background workers, and leaves the search index alone. The migrations only add, so the previous release runs on them now and after a rollback. While a migration holds the write lock, the previous api still reads the cache, but its cache writes wait 5 seconds and fail and its `/api/health` answers 503. A failure, or the end of the phase's own 10-minute limit, stops the release here, as in step 1, with the previous api still serving.
6. While the api image changes, stops the api and copies `pypx.db-search` with its `-wal` and `-shm` files to `.search-rollback/` in the volume, then compares the copies. A release can convert the index in place, and the api of the release before it then runs on the converted index: it rebuilds its search table but ignores every package it ingests afterwards, because the converted table needs a column that api does not write. A release that keeps the api image skips the room check of step 4, the cache phase of step 5 and this copy, because that api cannot change the index.
7. When the API image changes and supports database preparation, runs it in a one-off container again, now with the api stopped. With label `2` it runs `pypx-api prepare-databases search`, which opens the search index and converts it when its schema changed. An image with label `1`, from before the phases, runs `pypx-api prepare-databases`, which migrates the cache database, deletes the cached results of older docs extractor versions and converts the index in one command. The conversion is protected by the copy from step 6. Preparation logs the time each step takes. If it fails or reaches its separate 10-minute limit, the one-off exits and the previous release is restored before the new API service is started. Older images without the label, such as a historical tag used for a manual rollback, skip steps 5 and 7.
8. Runs `docker compose up -d --wait`. Compose recreates only services whose image or configuration changed. Caddy receives only `DOMAIN` and `CADDY_ORIGIN_PULLS` from `.env`, so changing the app images alone leaves Caddy running. `release.sh` reloads Caddy in place when the Caddyfile changed.
9. Requests `/`, `/api/health` and `/api/search?q=requests` through Cloudflare. Keep these routes out of edge cache rules so they exercise the deployed origin. This also checks the edge-to-origin TLS path when Authenticated Origin Pulls is enabled; a Cloudflare outage can fail the release probe. The isolated release test substitutes its local Caddy and CA.
10. On success, makes the staged directory the last good config with one rename of `.applied/current`, so the compose file, Caddyfile and image references of the release before stay together until those of the new release are recorded. Then removes `.applied/images.previous`, `.search-rollback/`, the older config directories, and the api and web images of every release but the new and the previous one; a removal that fails only prints a warning and never fails a release that is recorded. When the rename fails the release is rolled back, because a release that runs without being recorded would leave the next rollback with the wrong files.
11. On any failure, prints `docker compose ps` and the last 30 log lines of each container, then restores the previous image references (those in the override file, or those the running containers were started from when it has none), compose file, Caddyfile and search index, waits for health, repeats the probe and exits non-zero. The workflow stops there, so `latest` and the GitHub release do not move. The log says `Rollback failed` when the previous release does not come back either. When the references or the compose file and Caddyfile cannot be put back, it restores no index and recreates no service, because they would run under files it could not restore. If step 7 had not started, it starts the containers it stopped by their ids, without reading the compose file. Otherwise it leaves the previous API stopped so it cannot write to an index that may already be converted. It names the override or the config to put back by hand: `.applied/images.previous` and the directory `.applied/current` names. It also names `.search-rollback/` if that holds an index to put back by hand.

The copy in step 6 costs the time to copy and compare the index with the api stopped, on top of the restart the new image needs anyway.

Neither phase deletes the cached docs, docs-err, diff and diffjson results of an older docs extractor version. Their keys name the version, so the new API never reads them, and it deletes them in the background once it starts: a few rows per write, with a pause between writes at least as long as the write took, so its readiness check and its cache writes go on meanwhile. A rollback after that only rebuilds the previous release's results on demand.

Of the preparation, only step 7 runs while the API is stopped, so a slow cache migration slows the previous release instead of extending the outage; a search index conversion still extends it. The v1.5.5 deploy, whose image did all its preparation in one command with the API stopped, spent 5 min 35 s migrating the cache database, 3 min 49 s deleting 11,744 stale docs rows and 29 s converting the search index, 6 s short of the 10-minute limit. Preparation does not use up the 90-second API health start period or the deploy's 180-second Compose wait: those apply only after preparation finishes. A genuine readiness failure still rolls back under the same health policy.

To roll back by hand, first put the `docker-compose.yml` (from `deploy/docker-compose.prod.yml`) and the `Caddyfile` of that release in `/opt/pypx`, taken from its tag in the repository: `release.sh` keeps the files on the host, and the Caddyfile of a newer release can be wrong for an older web image. Then run `release.sh` there with the images of the earlier release, whose `v<version>` tags stay in GHCR. It runs those images even when the compose file names others:

```bash
PYPX_API_IMAGE=ghcr.io/mattstrayer/pypx/api:v1.2.2 PYPX_WEB_IMAGE=ghcr.io/mattstrayer/pypx/web:v1.2.2 bash release.sh v1.2.2
```

`release.sh` saves the search index as it is now, so a rollback by hand past a release that converted the index leaves the older api on the converted one. To give it a usable index, stop the api, delete `pypx.db-search`, `pypx.db-search-wal` and `pypx.db-search-shm` in the volume and start it again; its worker fills the index as on a fresh volume.

When a log says `Rollback failed`, or a later release stops because `.applied/images.previous` or `.search-rollback/` is still there, the previous release has to be put back by hand. `.applied/images.previous` holds the image references to restore when the rollback could not rename them back. `.search-rollback/` is the index from before the release, complete only when it holds a file named `complete`; a release that passed and could not remove it leaves one too. Run the lines below from `/opt/pypx`. Each runs only when the one before succeeded, so a failure leaves everything after it untouched: fix the cause and run the block again, which starts from the top without harm.

```bash
cd /opt/pypx &&
last=".applied/$(cat .applied/current)" &&
if [ -f "$last/docker-compose.override.yml" ]; then cp "$last/docker-compose.override.yml" .; elif [ -f .applied/images.previous ]; then cp .applied/images.previous docker-compose.override.yml; fi &&
rm -f .applied/images.previous &&
cp "$last/docker-compose.yml" "$last/Caddyfile" . &&
vol() { docker compose run --rm --no-deps -T --user 0 --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --entrypoint /bin/sh api -c "$1"; } &&
snapshot=$(vol 'if [ -f /data/.search-rollback/complete ]; then echo complete; else echo none; fi') &&
{ [ "$snapshot" != complete ] || { docker compose stop api &&
  vol 'set -e
cd /data
[ -f .search-rollback/complete ]
rm -f pypx.db-search pypx.db-search-wal pypx.db-search-shm
for f in pypx.db-search pypx.db-search-wal pypx.db-search-shm; do
  if [ -f ".search-rollback/$f" ]; then cp -p ".search-rollback/$f" "$f"; fi
done
sync'; }; } &&
docker compose up -d --wait &&
docker compose exec -T caddy caddy reload --config /etc/caddy/Caddyfile &&
curl --fail --silent --show-error --max-time 15 https://pypx.app/api/health &&
vol 'rm -rf /data/.search-rollback'
```

The first lines put back the image references and the config of the last good release, from the directory `.applied/current` names, which holds the references that release ran (a host that has no recorded references yet falls back to `.applied/images.previous`). The index is restored only when `.search-rollback/` holds a complete copy, which is checked before the api stops: without one the index and the running api are left as they are, and the unfinished copy a failed save leaves is removed at the end. The restore stops at the first file that fails to copy and leaves the copy as it is, with the api stopped: fix the cause and run the block again. A complete copy that holds no index files is the copy of an index that did not exist, and restoring it removes the current index files, so the worker fills a new one. The copy is removed only after the site answers.

After a release that passed and left only `.search-rollback/`, nothing needs restoring; this one command removes the copy and can run in a fresh shell:

```bash
cd /opt/pypx && docker compose run --rm --no-deps -T --user 0 --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --entrypoint /bin/sh api -c 'rm -rf /data/.search-rollback'
```

`deploy/test-release.sh` runs `release.sh` against the production compose file and the Caddyfile with stand-in images from a local registry, covering a good deploy, both failure modes, a missing image, a Caddyfile change, a release that cannot prepare its databases or cannot restore its old config after preparation, a cache phase that fails while the previous api serves, an image from before the cache and search phases, a release that rewrites the search index and then fails or passes, a release that has no room to save the index, a web-only release that must leave the api container alone, a compose file that names `:latest`, files that cannot be written or recorded, a rollback that cannot put the references or the files back, a cleanup that fails after a release passed, and a copy of the index left by an earlier release. It also runs the recovery commands above, taken from this file, over the states those leave: no copy of the index, an unfinished copy, a complete copy, and a complete copy of an index that did not exist. It needs Docker and takes about ten minutes.

A fresh volume has an empty search index, so `/api/health` answers 503 until the API's worker has stored the first packages of PyPI's index, which takes seconds when PyPI answers. If PyPI is unreachable, the API stays unready, the first deploy fails its check; run it again once PyPI is back.

The workflow (`.github/workflows/deploy.yml`) runs two jobs:

- `deploy` tags the version and retags the CI-built images with it, then syncs `release.sh`, the compose file and Caddyfile to the droplet as described above. `release.sh` recreates the services whose image changed, checks the public site through Caddy and rolls back on failure. Only after it passes does the workflow move the registry's `latest` tags. The root SSH key exists on that runner only from the SSH setup step until the step right after the deploy, which removes it even when the deploy fails.
- `release` needs `deploy`, never sees the SSH key and holds `contents: write` only. It installs git-cliff from a pinned release asset whose sha256 is recorded in the workflow, renders the notes without the token, and then creates the GitHub release.

This workflow, Invalidate Cache and Origin Pulls read the droplet's identity from GitHub settings:

| Setting | Kind | Holds |
|---|---|---|
| `DROPLET_HOST` | secret | the droplet's address |
| `DROPLET_SSH_KEY` | secret | the private key for `root` on the droplet |
| `DROPLET_HOST_KEY` | repository variable | the droplet's public host key, one `<type> <base64 key>` line per key, with no host column |

The workflows write `DROPLET_HOST_KEY` to `known_hosts` and connect with `StrictHostKeyChecking=yes`, so a host that presents any other key is refused. They fail before connecting when the variable is empty or malformed. To set it, run `ssh-keyscan -t ed25519 <droplet host>` and keep the part after the host name. Confirm it against `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on the droplet. Update the variable if the droplet is rebuilt.

Invalidate Cache also needs [Cloudflare settings](../cloudflare-setup.md#invalidate-cache-workflow-setup) to purge package pages or the popular list from the edge.

## Container hardening

`deploy/docker-compose.prod.yml` runs every container with a read-only root filesystem and a `/tmp` tmpfs, all capabilities dropped, `no-new-privileges` and a process limit. Caddy adds back `NET_BIND_SERVICE` to bind ports 80 and 443; it does not receive the API tokens or the zone's client private key. The API image runs as uid 10001 and the web image as `node`.

A new `api_data` volume takes its owner from `/data` in the API image.

`scripts/prod-compose-smoke.sh` checks all of this against real containers, and runs in the `compose-smoke` CI job. Run it locally with Docker and it builds the two images itself. A local `docker compose up` volume created before the API image dropped root needs a one-time `docker compose run --rm --user 0 --entrypoint chown api -R 10001:10001 /data`, or `docker compose down -v` to discard it.

## Data Persistence

Only the Go API has persistent state — the `api_data` named volume contains:
- `pypx.db` — the TTL cache (can be deleted to clear all cached API responses). A daily worker sweep deletes rows well past their family's TTL (`docs-err:` after a day, `diff:` rows not read in 30 days, `raw:`, `simple:`, `pkg:`, `stats:`, `security:`, `extras:` and `changelog:` after 30 days) and returns the space to the disk with incremental vacuum. It writes in short steps and pauses after each one, so cache writes and the readiness check do not wait behind it. The first sweep rewrites a file made before this existed once with VACUUM, which blocks cache writes and fails the readiness check until it finishes: about 2.5 minutes for a 1 GB cache on the production volume.
- `pypx.db-search` — the FTS5 search index (refilled from PyPI by the background worker; a release that changes its schema converts or rebuilds it in the database preparation step, before the API starts)
- `pypx.db-search-shm`, `pypx.db-search-wal` — SQLite WAL mode files
- `.search-rollback/` — present only while a release that changes the api image is deploying: the copy of the search index that a rollback puts back (see Production deploys). It is removed when the release ends, unless the rollback failed or the removal did.

All other services are stateless. Redeploying Nuxt has zero data impact.

[`deploy/BACKUP.md`](../../deploy/BACKUP.md) describes backing up and restoring the volume.

## Health Checks

| Service | Check command | Interval | Start period |
|---|---|---|---|
| api | `wget -q --spider http://localhost:8080/api/health` | 30s | 90s |
| web | `wget -q --spider http://localhost:3000` | 30s | 15s |

`/api/health` is a readiness check: it answers 200 only when the cache and search databases accept a write and read, the search index holds packages and `/data` has 50 MiB free. Otherwise it answers 503 and the body names the failing check, so the Docker health check, `docker compose up --wait` and the monitor below all fail on a full disk or a broken database.

The API logs `opening cache database` and `opening search index` as it starts each one, and how long each took, before `server listening`. `/api/health` logs its first answer and each change of it, with the error behind every failed check, and nothing while the answer stays the same. A failed release prints these lines with the rest of the container log, so its log shows the step a new API stopped in, or the check that kept it unready.

All services have `restart: unless-stopped` — they automatically recover from crashes.

## Monitoring

The **Uptime** workflow runs `scripts/check-uptime.sh` every 15 minutes and fails when `/`, `/api/health` or `/packages/requests` on pypx.app does not answer 200. GitHub emails a failed scheduled run to the user who last changed the workflow's cron line, provided their Actions notification settings allow it, so check those settings after changing the schedule. GitHub pauses scheduled workflows in a repository with no activity for 60 days; re-enable the workflow if that happens.

## Logs

Every service in `deploy/docker-compose.prod.yml` rotates its json-file logs at 50 MB, three files. `deploy/provision.sh` sets the same limits as the Docker daemon default for containers started outside compose. The daemon default applies only to containers created after it is set, so on an existing droplet add the file below and recreate the services:

```json
{"log-driver":"json-file","log-opts":{"max-size":"50m","max-file":"3"}}
```

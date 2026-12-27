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
    tls internal   # in every environment; Cloudflare runs in Full, not Full (strict)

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

A DigitalOcean cloud firewall allows ports 80 and 443 from Cloudflare's ranges only, so the origin cannot be reached around Cloudflare; see "Close the origin" in `docs/cloudflare-setup.md`.

## Cloudflare Configuration

See `docs/cloudflare-setup.md` for the full setup guide. Key settings:

**Cache Rules:**
| URL pattern | Edge TTL | Browser TTL |
|---|---|---|
| `pypx.app/api/packages/{name}` (one path segment), `pypx.app/api/popular` | The API's own `Cache-Control` (1 hour for a package page, 6 hours for the popular list); no `Cache-Control`, or a status of 400 or above, is not cached | Respect origin |
| `pypx.app/llms.txt` | A fixed time of 2 hours or more (the Free plan's shortest) | Respect origin |
| `/api/*` when `Accept` contains `text/` | Bypass (listed after the package rule so it wins) | — |

The other package routes (`/api/packages/{name}/stats`, `/security`, `/changelog`, `/docs` and so on), search, HTML pages and `/_nuxt/*` have no rule: the API's own cache serves the package routes, search and HTML are not cached, and Cloudflare already caches the hashed `/_nuxt/*` files.

**SSL/TLS:** Full mode — Cloudflare ↔ origin uses HTTPS with Caddy's internal-CA certificate, which Cloudflare does not validate. Full (strict) needs an Origin CA certificate in Caddy first.

**WAF:** Bot management enabled, DDoS protection on.

## Environment Variables

For production deployment, create a `.env` file at the repo root:

```bash
DOMAIN=pypx.app
GITHUB_TOKEN=ghp_...          # Strongly recommended — avoids 60 req/hr GitHub limit
GITLAB_TOKEN=glpat-...        # Optional
```

All other variables have sensible defaults in `docker-compose.yml`.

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

The Deploy workflow does not build images. It resolves the `sha-<short commit>` images that the Docker workflow built, scanned and pushed on `main` for the commit being deployed, and passes their digests to the Droplet as `PYPX_API_IMAGE` and `PYPX_WEB_IMAGE`, which `deploy/docker-compose.prod.yml` reads. A commit whose Docker run has not finished, or failed its scan, has no image, and the deploy stops before it touches production. After the images are pinned, the workflow tags them `v<version>`, and tags them `latest` once the release passes its checks.

The workflow copies `docker-compose.yml`, the Caddyfile and `release.sh` to `/opt/pypx` and runs `release.sh v<version>` there with the two image references. `release.sh`:

1. Pulls the new images. One that is missing stops here, restores the last good compose file and Caddyfile, and leaves production running as it was.
2. Writes the references to `/opt/pypx/.env` as `PYPX_API_IMAGE` and `PYPX_WEB_IMAGE` and runs `docker compose up -d --wait`. Compose recreates only services whose image or configuration changed. Caddy takes only `DOMAIN` from `.env`, so a new release leaves it running; the one release that first ships this setting recreates it once. `release.sh` reloads Caddy in place when the Caddyfile changed.
3. Requests `/`, `/api/health` and `/api/search?q=requests` through Caddy on the droplet (`curl --resolve pypx.app:443:127.0.0.1`).
4. On success, saves the compose file and Caddyfile as `.applied/` and removes the api and web images of every release but the new and the previous one; a removal that fails only prints a warning.
5. On any failure, restores the previous images (those in `.env`, or those the running containers were started from when `.env` has none), compose file and Caddyfile, waits for health, repeats the probe and exits non-zero. The workflow stops there, so `latest` and the GitHub release do not move. The log says `Rollback failed` when the previous release does not come back either.

A release whose api converts data before it listens gets about two and a half minutes: the api health check ignores failures for its first 90 seconds, three more mark it unhealthy, and `release.sh` waits up to 180 seconds. With these settings a stand-in api that listened after 130 seconds deployed and one that listened after 170 seconds failed and was rolled back. A release that needs longer must raise `start_period` for the api in `deploy/docker-compose.prod.yml`, and `WAIT_TIMEOUT` with it. The cost is that an api that never listens is declared unhealthy about a minute later than it would be with a 10 second start period, so a failed deploy keeps the site down that much longer before the rollback starts.

To roll back by hand, run `release.sh` in `/opt/pypx` with the images of an earlier release, whose `v<version>` tags stay in GHCR:

```bash
PYPX_API_IMAGE=ghcr.io/mattstrayer/pypx/api:v1.2.2 PYPX_WEB_IMAGE=ghcr.io/mattstrayer/pypx/web:v1.2.2 bash release.sh v1.2.2
```

`deploy/test-release.sh` runs `release.sh` against the production compose file and the Caddyfile with stand-in images from a local registry, covering a good deploy, both failure modes, a missing image and a Caddyfile change. It needs Docker and takes about ten minutes.

A fresh volume has an empty search index, so `/api/health` answers 503 until the API's worker has stored the first packages of PyPI's index, which takes seconds when PyPI answers. If PyPI is unreachable, the API stays unready, the first deploy fails its check; run it again once PyPI is back.

The workflow (`.github/workflows/deploy.yml`) runs two jobs:

- `deploy` tags the version and retags the CI-built images with it, then syncs the compose file, Caddyfile and `release.sh` to the droplet. It runs `own-api-data.sh`, then `release.sh`, which recreates the services whose image changed, checks the public site through Caddy and rolls back on failure. Only after it passes does the workflow move the registry's `latest` tags. The root SSH key exists on that runner only from the SSH setup step until the step right after the deploy, which removes it even when the deploy fails.
- `release` needs `deploy`, never sees the SSH key and holds `contents: write` only. It installs git-cliff from a pinned release asset whose sha256 is recorded in the workflow, renders the notes without the token, and then creates the GitHub release.

Both this workflow and Invalidate Cache read the droplet's identity from GitHub settings:

| Setting | Kind | Holds |
|---|---|---|
| `DROPLET_HOST` | secret | the droplet's address |
| `DROPLET_SSH_KEY` | secret | the private key for `root` on the droplet |
| `DROPLET_HOST_KEY` | repository variable | the droplet's public host key, one `<type> <base64 key>` line per key, with no host column |

The workflows write `DROPLET_HOST_KEY` to `known_hosts` and connect with `StrictHostKeyChecking=yes`, so a host that presents any other key is refused. They fail before connecting when the variable is empty or malformed. To set it, run `ssh-keyscan -t ed25519 <droplet host>` and keep the part after the host name. Confirm it against `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on the droplet. Update the variable if the droplet is rebuilt.

## Container hardening

`deploy/docker-compose.prod.yml` runs every container with a read-only root filesystem and a `/tmp` tmpfs, all capabilities dropped, `no-new-privileges` and a process limit. Caddy adds back `NET_BIND_SERVICE` to bind ports 80 and 443, and receives only `DOMAIN`, not the API tokens. The API image runs as uid 10001 and the web image as `node`.

A new `api_data` volume takes its owner from `/data` in the API image. A volume created while the API ran as root needs `deploy/own-api-data.sh` once, which the Deploy workflow runs before it recreates the services. A marker file in the volume makes later runs do nothing, so the call and the script can be deleted after the first production deploy.

`scripts/prod-compose-smoke.sh` checks all of this against real containers, starting from a root-owned volume, and runs in the `compose-smoke` CI job. Run it locally with Docker and it builds the two images itself. A local `docker compose up` volume created before the API image dropped root needs a one-time `docker compose run --rm --user 0 --entrypoint chown api -R 10001:10001 /data`, or `docker compose down -v` to discard it.

## Data Persistence

Only the Go API has persistent state — the `api_data` named volume contains:
- `pypx.db` — the TTL cache (can be deleted to clear all cached API responses). A daily worker sweep deletes rows well past their family's TTL (`docs-err:` after a day, `diff:` rows not read in 30 days, `raw:`, `pkg:`, `stats:`, `security:`, `extras:` and `changelog:` after 30 days) and returns the space to the disk with incremental vacuum. The first sweep rewrites a file made before this existed once, which pauses cache writes briefly.
- `pypx.db-search` — the FTS5 search index (refilled from PyPI by the background worker; a release that changes its schema converts or rebuilds it once at startup, about 15 seconds at 980K names, before the API listens)
- `pypx.db-search-shm`, `pypx.db-search-wal` — SQLite WAL mode files

All other services are stateless. Redeploying Nuxt has zero data impact.

[`deploy/BACKUP.md`](../../deploy/BACKUP.md) describes backing up and restoring the volume.

## Health Checks

| Service | Check command | Interval | Start period |
|---|---|---|---|
| api | `wget -q --spider http://localhost:8080/api/health` | 30s | 10s |
| web | `wget -q --spider http://localhost:3000` | 30s | 15s |

`/api/health` is a readiness check: it answers 200 only when the cache and search databases accept a write and read, the search index holds packages and `/data` has 50 MiB free. Otherwise it answers 503 and the body names the failing check, so the Docker health check, `docker compose up --wait` and the monitor below all fail on a full disk or a broken database.

All services have `restart: unless-stopped` — they automatically recover from crashes.

## Monitoring

The **Uptime** workflow runs `scripts/check-uptime.sh` every 15 minutes and fails when `/`, `/api/health` or `/packages/requests` on pypx.app does not answer 200. GitHub emails a failed scheduled run to the user who last changed the workflow's cron line, provided their Actions notification settings allow it, so check those settings after changing the schedule. GitHub pauses scheduled workflows in a repository with no activity for 60 days; re-enable the workflow if that happens.

## Logs

Every service in `deploy/docker-compose.prod.yml` rotates its json-file logs at 50 MB, three files. `deploy/provision.sh` sets the same limits as the Docker daemon default for containers started outside compose. The daemon default applies only to containers created after it is set, so on an existing droplet add the file below and recreate the services:

```json
{"log-driver":"json-file","log-opts":{"max-size":"50m","max-file":"3"}}
```

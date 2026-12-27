#!/usr/bin/env bash
# Starts deploy/docker-compose.prod.yml the way the droplet runs it (a project
# directory holding the compose file, Caddyfile, .env and own-api-data.sh) and
# fails unless every container is hardened and the site serves.
#
# It first rebuilds the state a production volume is in when this change ships:
# an api_data volume written by the old root API. That makes the one-time
# ownership step and the non-root API run against realistic data. Once the stack
# serves, the step runs again beside the compose-managed API and must leave it
# serving when it cannot start its one-off container or cannot chown.
#
# Environment: BUILD=0 uses API_IMAGE and WEB_IMAGE as they are instead of
# building them from api/Dockerfile and web/Dockerfile.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
PROJECT=${PROJECT:-pypx-prod-smoke}
HTTPS_PORT=${HTTPS_PORT:-18443}
HTTP_PORT=${HTTP_PORT:-18080}
BUILD=${BUILD:-1}
API_IMAGE=${API_IMAGE:-pypx-prod-smoke/api:local}
WEB_IMAGE=${WEB_IMAGE:-pypx-prod-smoke/web:local}

if docker compose version >/dev/null 2>&1; then
  COMPOSE="docker compose"
else
  COMPOSE="docker-compose"
fi
export COMPOSE COMPOSE_PROJECT_NAME="$PROJECT"
dc() { $COMPOSE "$@"; }

WORK=$(mktemp -d "${TMPDIR:-/tmp}/prod-compose-smoke.XXXXXX")
VOLUME="${PROJECT}_api_data"
LEGACY="${PROJECT}-legacy-api"
STARTED=0

cleanup() {
  status=$?
  if [ "$status" -ne 0 ] && [ "$STARTED" -eq 1 ]; then
    (cd "$WORK" && dc ps -a && dc logs --tail=40) || true
  fi
  docker rm -f "$LEGACY" >/dev/null 2>&1 || true
  (cd "$WORK" && dc down --volumes --remove-orphans >/dev/null 2>&1) || true
  docker volume rm "$VOLUME" >/dev/null 2>&1 || true
  if [ "$BUILD" = 1 ]; then
    docker rmi "$API_IMAGE" "$WEB_IMAGE" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
  exit "$status"
}
trap cleanup EXIT

ok() { echo "ok   $*"; }
fail() { echo "FAIL $*" >&2; exit 1; }
expect() { # expect <description> <want> <got>
  [ "$2" = "$3" ] && ok "$1 = $3" || fail "$1: want '$2', got '$3'"
}

if [ "$BUILD" = 1 ]; then
  docker build -q -t "$API_IMAGE" -f "$ROOT/api/Dockerfile" "$ROOT" >/dev/null
  docker build -q -t "$WEB_IMAGE" -f "$ROOT/web/Dockerfile" "$ROOT" >/dev/null
fi

# The droplet's /opt/pypx: same file names, so the compose file and the
# ownership script run unmodified. Only the images and published ports differ.
cp "$ROOT/deploy/docker-compose.prod.yml" "$WORK/docker-compose.yml"
cp "$ROOT/Caddyfile" "$ROOT/deploy/own-api-data.sh" "$WORK/"
cat > "$WORK/docker-compose.override.yml" <<EOF
services:
  caddy:
    ports: !override
      - "${HTTP_PORT}:80"
      - "${HTTPS_PORT}:443"
  api:
    image: ${API_IMAGE}
  web:
    image: ${WEB_IMAGE}
EOF
cat > "$WORK/.env" <<EOF
DOMAIN=localhost
NUXT_APP_SECRET=$(openssl rand -hex 32)
GITHUB_TOKEN=smoke-github-token
GITLAB_TOKEN=smoke-gitlab-token
EOF
cd "$WORK"

# --- A volume written by the old, root-running API -----------------------------
# Labelled the way Compose labels its own volumes, so it adopts this one without a warning.
docker volume create --label "com.docker.compose.project=$PROJECT" --label com.docker.compose.volume=api_data "$VOLUME" >/dev/null
docker run -d --name "$LEGACY" --user 0 -e API_PORT=8080 -e SQLITE_PATH=/data/pypx.db \
  -v "$VOLUME:/data" "$API_IMAGE" >/dev/null
for _ in $(seq 1 60); do
  docker exec "$LEGACY" wget -q --spider http://localhost:8080/api/health 2>/dev/null && break
  sleep 1
done
docker exec "$LEGACY" wget -q --spider http://localhost:8080/api/health || fail "legacy API did not start"
docker stop -t 20 "$LEGACY" >/dev/null
docker rm "$LEGACY" >/dev/null
docker run --rm --user 0 -v "$VOLUME:/data" --entrypoint /bin/sh "$API_IMAGE" \
  -c 'chown -R 0:0 /data' # a volume created before the image owned /data is root-owned
legacy_owner=$(docker run --rm --user 0 -v "$VOLUME:/data" --entrypoint stat "$API_IMAGE" -c '%u' /data /data/pypx.db | tr '\n' ' ')
expect "legacy volume owner (dir, db)" "0 0 " "$legacy_owner"
if docker run --rm -v "$VOLUME:/data" --entrypoint /bin/sh "$API_IMAGE" -c 'touch /data/probe' 2>/dev/null; then
  fail "non-root API could write to a root-owned volume, so the ownership step proves nothing"
fi
ok "non-root API cannot write to the legacy volume before the ownership step"

# --- The deploy: ownership step, then recreate -----------------------------------
sh ./own-api-data.sh
sh ./own-api-data.sh | grep -q "already belongs" || fail "second run of own-api-data.sh is not a no-op"
ok "own-api-data.sh is a no-op on its second run"
STARTED=1
dc up -d --force-recreate --wait --wait-timeout 240

owner=$(docker run --rm --user 0 -v "$VOLUME:/data" --entrypoint stat "$API_IMAGE" -c '%u' /data /data/pypx.db /data/.owned-by-10001 | tr '\n' ' ')
expect "api_data owner (dir, db, marker)" "10001 10001 10001 " "$owner"

# --- Runtime hardening ----------------------------------------------------------
inspect() { docker inspect --format "$2" "$(dc ps -q "$1")"; }
for svc in caddy api web; do
  expect "$svc read-only root" true "$(inspect "$svc" '{{.HostConfig.ReadonlyRootfs}}')"
  expect "$svc cap_drop" "[ALL]" "$(inspect "$svc" '{{.HostConfig.CapDrop}}')"
  expect "$svc no-new-privileges" "[no-new-privileges:true]" "$(inspect "$svc" '{{.HostConfig.SecurityOpt}}')"
  expect "$svc /tmp tmpfs" "true" "$(inspect "$svc" '{{range $k, $v := .HostConfig.Tmpfs}}{{if eq $k "/tmp"}}true{{end}}{{end}}')"
  cid=$(dc ps -q "$svc")
  docker exec "$cid" sh -c 'touch /tmp/probe' || fail "$svc cannot write /tmp"
  ok "$svc writes /tmp"
done
expect "caddy cap_add" "[CAP_NET_BIND_SERVICE]" "$(inspect caddy '{{.HostConfig.CapAdd}}')"
expect "api cap_add" "[]" "$(inspect api '{{.HostConfig.CapAdd}}')"
expect "web cap_add" "[]" "$(inspect web '{{.HostConfig.CapAdd}}')"
expect "caddy pids limit" 100 "$(inspect caddy '{{.HostConfig.PidsLimit}}')"
expect "api pids limit" 256 "$(inspect api '{{.HostConfig.PidsLimit}}')"
expect "web pids limit" 256 "$(inspect web '{{.HostConfig.PidsLimit}}')"

expect "api uid" 10001 "$(docker exec "$(dc ps -q api)" id -u)"
expect "web uid" 1000 "$(docker exec "$(dc ps -q web)" id -u)"
expect "web user name" node "$(docker exec "$(dc ps -q web)" id -un)"
# CapEff is the capability set the process really holds: NET_BIND_SERVICE is bit 10.
expect "caddy effective capabilities" 0000000000000400 "$(docker exec "$(dc ps -q caddy)" sh -c 'grep ^CapEff /proc/self/status | cut -f2')"
expect "api effective capabilities" 0000000000000000 "$(docker exec "$(dc ps -q api)" sh -c 'grep ^CapEff /proc/self/status | cut -f2')"
expect "web effective capabilities" 0000000000000000 "$(docker exec "$(dc ps -q web)" sh -c 'grep ^CapEff /proc/self/status | cut -f2')"

if docker exec "$(dc ps -q api)" touch /pypx-api.planted 2>/dev/null; then fail "api image filesystem is writable"; fi
if docker exec "$(dc ps -q web)" touch /app/planted 2>/dev/null; then fail "web image filesystem is writable"; fi
if docker exec "$(dc ps -q caddy)" touch /etc/caddy/planted 2>/dev/null; then fail "caddy filesystem is writable"; fi
ok "api, web and caddy cannot write outside their volumes and /tmp"
docker exec "$(dc ps -q api)" touch /data/probe || fail "api cannot write /data"
ok "api writes /data"

if docker exec "$(dc ps -q caddy)" env | grep -Eq 'smoke-(github|gitlab)-token|NUXT_APP_SECRET'; then
  fail "caddy environment holds API tokens or the app secret"
fi
docker exec "$(dc ps -q api)" env | grep -q '^GITHUB_TOKEN=smoke-github-token$' || fail "api lost its tokens"
ok "caddy holds no tokens; api still does"
if dc logs caddy 2>&1 | grep -q '"level":"error"'; then
  dc logs caddy 2>&1 | grep '"level":"error"' >&2
  fail "caddy logged an error while starting on a read-only root"
fi
ok "caddy starts without errors"

# --- It serves ------------------------------------------------------------------
BASE="https://localhost:${HTTPS_PORT}"
curl_ok() { curl -fsSk --max-time 30 "$@"; }
for _ in $(seq 1 30); do
  curl_ok -o /dev/null "$BASE/api/health" 2>/dev/null && break
  sleep 2
done
curl_ok -o /dev/null "$BASE/api/health" || fail "GET /api/health"
ok "GET /api/health"
curl_ok -o /dev/null "$BASE/" || fail "GET /"
ok "GET /"
curl_ok -o /dev/null "$BASE/api/search?q=requests" || fail "GET /api/search?q=requests"
ok "GET /api/search?q=requests"

# A page that renders still serves its OG image from a writable path only.
og=$(curl_ok "$BASE/" | grep -oE '<meta property="og:image" content="[^"]+"' | head -1 | sed -E 's/.*content="([^"]+)"/\1/' || true)
[ -n "$og" ] || fail "no og:image on /"
type=$(curl_ok -o /dev/null -w '%{content_type}' "$BASE/${og#https://*/}") || fail "OG image request"
expect "OG image content type" image/png "$type"

# A write that fails on the read-only root or as the non-root user shows up in a log first.
no_permission_errors() {
  if dc logs 2>&1 | grep -Ei 'EROFS|EACCES|read-only file system|permission denied|unable to open database'; then
    fail "a container logged a filesystem permission error"
  fi
  ok "no filesystem permission errors in any container log"
}
no_permission_errors

# --- The ownership step while the compose-managed API runs ------------------------
# A real deploy runs own-api-data.sh with the old API up. Removing the marker gives
# the step work again, so each way it can end is shown against the running API.
docker exec "$(dc ps -q api)" rm /data/.owned-by-10001
# -a: the API is meant to be stopped at one point, and ps -q lists only running containers.
api_running() { docker inspect --format '{{.State.Running}}' "$(dc ps -aq api)"; }
api_started() { docker inspect --format '{{.State.StartedAt}}' "$(dc ps -aq api)"; }
marker_present() { docker run --rm -v "$VOLUME:/data" --entrypoint /bin/sh "$API_IMAGE" -c 'test -e /data/.owned-by-10001'; }
api_serves() {
  for _ in $(seq 1 30); do
    curl_ok -o /dev/null "$BASE/api/health" 2>/dev/null && return 0
    sleep 2
  done
  return 1
}
FILES="-f docker-compose.yml -f docker-compose.override.yml"

# One-off container cannot start: Compose exits 1, which must not read as "marker absent".
cat > broken-image.yml <<EOF
services:
  api:
    image: ${PROJECT}-missing/api:none
    pull_policy: never
EOF
started_before=$(api_started)
if COMPOSE="$COMPOSE $FILES -f broken-image.yml" sh ./own-api-data.sh >/dev/null 2>&1; then
  fail "own-api-data.sh succeeded although its one-off container cannot start"
fi
expect "api still running after a one-off container that cannot start" true "$(api_running)"
expect "api not restarted by that failure" "$started_before" "$(api_started)"
! marker_present || fail "marker written by a step that never ran"
ok "a one-off container that cannot start leaves the API serving"

# chown fails after the API was stopped: the old API must serve again.
cat > readonly-data.yml <<EOF
services:
  api:
    volumes:
      - api_data:/data:ro
EOF
if COMPOSE="$COMPOSE $FILES -f readonly-data.yml" sh ./own-api-data.sh >/dev/null 2>&1; then
  fail "own-api-data.sh succeeded on a read-only volume"
fi
expect "api running after a failed chown" true "$(api_running)"
[ "$(api_started)" != "$started_before" ] || fail "api was not stopped and started again around the failed chown"
api_serves || fail "api does not serve after a failed chown"
! marker_present || fail "marker written by a failed chown"
ok "a failed chown starts the API again"

# The step that works: the API stops for it, the deploy's recreate brings it back.
sh ./own-api-data.sh | grep -q "now belongs" || fail "own-api-data.sh did not hand the volume over"
expect "api stopped while its data is handed over" false "$(api_running)"
marker_present || fail "no marker after the ownership step"
dc up -d --force-recreate --wait --wait-timeout 240
owner=$(docker run --rm --user 0 -v "$VOLUME:/data" --entrypoint stat "$API_IMAGE" -c '%u' /data /data/pypx.db /data/.owned-by-10001 | tr '\n' ' ')
expect "api_data owner after the step ran beside a running API (dir, db, marker)" "10001 10001 10001 " "$owner"
api_serves || fail "api does not serve after the ownership step and recreate"
ok "api serves after the ownership step and the recreate"
no_permission_errors

echo "prod compose smoke passed"

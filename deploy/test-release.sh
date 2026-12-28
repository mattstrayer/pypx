#!/usr/bin/env bash
# Exercises deploy/release.sh against deploy/docker-compose.prod.yml and the
# real Caddyfile on this machine, with throwaway stand-ins for the api and web
# images served from a local registry, and checks the deploy and rollback
# behaviour:
#
#   - a failing first release over a stack the old workflow started, which has
#     no image references in .env and a volume the one-time ownership step has
#     not touched, returns the release that was running, under the Caddyfile
#     that was on the host before the release copied its own in
#   - a good release replaces api and web and leaves Caddy running untouched
#   - an api that never turns healthy is rolled back to the previous release
#   - an api that is healthy but fails the public probe is rolled back
#   - an image missing from the registry changes nothing, config files included,
#     and does not stop the api for the ownership step
#   - a changed Caddyfile is reloaded, and a rollback restores the old one
#   - a release that rewrites the search index and fails is rolled back with the
#     index it found, and one that passes leaves no copy behind
#   - a volume without room for the index copy fails the release before anything
#     stops, and a release that keeps the api image makes no copy
#   - only the running and the previous release stay on disk
#
# Needs docker, plus docker compose or docker-compose, and pulls registry:2 and
# the Caddy image the compose file pins when they are not present. Takes about
# ten minutes because it waits for real health checks; HARNESS_FAST=1 makes them
# poll every few seconds. Images are pulled by digest, as production does.
#
#   bash deploy/test-release.sh          run the checks
#   bash deploy/test-release.sh cleanup  remove what a failed run left behind
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
# The folder is bind-mounted into containers, so it must lie where the Docker
# daemon can share it; some desktop runtimes share only parts of the home folder.
work=${HARNESS_DIR:-$HOME/.cache/pypx-release-test}
project=pypxreleasetest
registry_name=$project-registry
test_label=pypx.release-test=1

# Use a client config of its own, so the run never reaches the credential
# helpers behind the user's registry logins. The stand-in images are built from
# the Caddy image the compose file pins and the registry image is public, so the
# run needs no registry login.
if [ -z "${DOCKER_HOST:-}" ]; then
  DOCKER_HOST=$(docker context inspect --format '{{.Endpoints.docker.Host}}')
  export DOCKER_HOST
fi
export DOCKER_CONFIG=$work.dockercfg
mkdir -p "$DOCKER_CONFIG"
echo '{}' > "$DOCKER_CONFIG/config.json"
[ ! -d "$HOME/.docker/cli-plugins" ] || ln -sfn "$HOME/.docker/cli-plugins" "$DOCKER_CONFIG/cli-plugins"

if docker compose version >/dev/null 2>&1; then
  engine="docker compose"
elif command -v docker-compose >/dev/null 2>&1; then
  engine="docker-compose"
else
  echo "docker compose or docker-compose is required" >&2
  exit 2
fi

cleanup() {
  [ -n "${HARNESS_LOG:-}" ] && [ -f "$work/release.log" ] && cp "$work/release.log" "$HARNESS_LOG"
  if [ -d "$work/stack" ]; then
    (cd "$work/stack" && COMPOSE_PROJECT_NAME=$project COMPOSE_FILE=docker-compose.yml:docker-compose.test.yml \
      NUXT_APP_SECRET=x $engine down --volumes --remove-orphans >/dev/null 2>&1) || true
  fi
  docker rm -f "$registry_name" >/dev/null 2>&1 || true
  docker image ls --filter "label=$test_label" -q | sort -u | xargs docker image rm -f >/dev/null 2>&1 || true
  rm -rf "$work" "$DOCKER_CONFIG"
}

if [ "${1:-}" = cleanup ]; then cleanup; exit 0; fi

trap cleanup EXIT
rm -rf "$work"
docker rm -f "$registry_name" >/dev/null 2>&1 || true
mkdir -p "$work/stack" "$work/build" "$work/refs"
stack=$work/stack
log=$work/release.log
failures=0

pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1" >&2; failures=$((failures + 1)); }
expect() { # description actual expected
  if [ "$2" = "$3" ]; then pass "$1 ($2)"; else fail "$1: got '$2', want '$3'"; fi
}

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }
http_port=$(free_port)
https_port=$(free_port)
registry_port=$(free_port)
prefix=127.0.0.1:$registry_port/pypx

# ---- a registry the images are pushed to and pulled from by digest ----
docker run -d --name "$registry_name" --label "$test_label" -p "127.0.0.1:$registry_port:5000" registry:2 >/dev/null
for _ in $(seq 1 30); do
  curl -fs "http://127.0.0.1:$registry_port/v2/" >/dev/null 2>&1 && break
  sleep 1
done
curl -fs "http://127.0.0.1:$registry_port/v2/" >/dev/null || { echo "registry did not start" >&2; exit 2; }

# ---- stand-in images: Caddy's file server serving the paths the probe requests.
# The base is the Caddy image the compose file pins, so nothing else is pulled.
# RELEASE makes every release's image differ, as a real build does.
caddy_image=$(sed -n 's/^ *image: \(caddy:.*\)$/\1/p' "$repo/deploy/docker-compose.prod.yml")
cat > "$work/build/Dockerfile" <<DOCKERFILE
FROM $caddy_image
ARG ROLE
ARG MODE
ARG RELEASE
LABEL $test_label
RUN mkdir -p /www/api \\
 && echo "\$RELEASE" > /www/release \\
 && echo '{"status":"ok"}' > /www/api/health \\
 && echo '{"results":[{"name":"requests"}]}' > /www/api/search \\
 && echo '<html>pypx</html>' > /www/index.html
RUN if [ "\$MODE" = nosearch ] || [ "\$MODE" = convert-fail ]; then rm /www/api/search; fi \\
 && if [ "\$ROLE" = api ]; then port=8080; else port=3000; fi \\
 && echo "exec caddy file-server --listen :\$port --root /www" > /start.sh \\
 && if [ "\$MODE" = dead ]; then echo 'exec sleep 100000' > /start.sh; fi \\
 && if [ "\$MODE" = convert ] || [ "\$MODE" = convert-fail ]; then \\
      printf 'echo "converted by %s" > /data/pypx.db-search\\necho wal-%s > /data/pypx.db-search-wal\\n' "\$RELEASE" "\$RELEASE" | cat - /start.sh > /start.new \\
      && mv /start.new /start.sh; fi
# The production api image runs as uid 10001 and the volume belongs to it once
# the ownership step has run, so a stand-in that writes the volume must too.
USER 10001:10001
ENTRYPOINT []
CMD ["sh", "/start.sh"]
DOCKERFILE

# publish builds one image, pushes it and forgets the local copy, so that the
# deploy has to pull it by digest. The reference is saved in $work/refs.
publish() { # release role mode
  local release=$1 role=$2 mode=$3 digest
  docker build -q --build-arg ROLE="$role" --build-arg MODE="$mode" --build-arg RELEASE="$release" \
    -t "$prefix/$role:$release" "$work/build" >/dev/null
  digest=$(docker push "$prefix/$role:$release" 2>&1 | sed -n 's/.*digest: \(sha256:[0-9a-f]*\).*/\1/p')
  [ -n "$digest" ] || { echo "push of $role $release gave no digest" >&2; exit 2; }
  docker image rm "$prefix/$role:$release" >/dev/null
  echo "$prefix/$role@$digest" > "$work/refs/$release.$role"
}
ref() { cat "$work/refs/$1.$2"; } # release role
digest_of() { local r; r=$(ref "$1" "$2"); echo "${r#*@}"; }

# What each release's api image does. v99 is never published: it stands for an
# image missing from the registry. The convert modes rewrite the search index in
# the data volume as they start, the way a release that migrates its schema does;
# convert-fail then fails the search probe, convert passes.
api_mode() {
  case "$1" in
    v3) echo dead ;;
    v4|v6) echo nosearch ;;
    v8) echo convert-fail ;;
    v9) echo convert ;;
    *) echo good ;;
  esac
}
publish_release() {
  publish "$1" api "$(api_mode "$1")"
  publish "$1" web good
}
missing=sha256:0000000000000000000000000000000000000000000000000000000000000000
echo "$prefix/api@$missing" > "$work/refs/v99.api"
echo "$prefix/web@$missing" > "$work/refs/v99.web"
for release in v0 v1 v2 v3 v4 v5 v6 v7 v8 v9 v10; do publish_release "$release"; done

# ---- the production compose file, Caddyfile and script under test ----
cp "$repo/deploy/docker-compose.prod.yml" "$stack/docker-compose.yml"
cp "$repo/Caddyfile" "$stack/Caddyfile"
cp "$repo/deploy/release.sh" "$stack/release.sh"
cp "$repo/deploy/own-api-data.sh" "$stack/own-api-data.sh"
cat > "$stack/.env" <<ENV
DOMAIN=pypx.app
NUXT_APP_SECRET=$(openssl rand -hex 32)
ENV
# Only host ports change; every other setting is the production file's. With
# HARNESS_FAST=1 the health checks also run every few seconds instead of every
# thirty, which shortens a run from ten minutes to a few and changes no logic.
cat > "$stack/docker-compose.test.yml" <<YAML
services:
  caddy:
    ports: !override
      - "127.0.0.1:${http_port}:80"
      - "127.0.0.1:${https_port}:443"
YAML
if [ "${HARNESS_FAST:-}" = 1 ]; then
  cat >> "$stack/docker-compose.test.yml" <<YAML
  api:
    healthcheck: {interval: 3s, timeout: 3s, retries: 3, start_period: 2s}
  web:
    healthcheck: {interval: 3s, timeout: 3s, retries: 3, start_period: 2s}
YAML
fi

export COMPOSE_PROJECT_NAME=$project COMPOSE_FILE=docker-compose.yml:docker-compose.test.yml
cd "$stack"
compose() { $engine "$@"; }

deploy() { # release [release whose api image to run]; output appended to $log, status returned
  echo "=== release.sh $1" >> "$log"
  local status=0
  PYPX_API_IMAGE=$(ref "${2:-$1}" api) PYPX_WEB_IMAGE=$(ref "$1" web) COMPOSE_COMMAND=$engine \
    IMAGE_PREFIX=$prefix PROBE_PORT=$https_port bash release.sh "$1" >> "$log" 2>&1 || status=$?
  return $status
}
cid() { compose ps -q "$1"; }
started_at() { docker inspect -f '{{.State.StartedAt}}' "$(cid "$1")"; }
# as_root runs a script on the data volume as root from the running api image.
as_root() {
  PYPX_API_IMAGE=$(running_ref api) compose run --rm --no-deps -T --user 0 \
    --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --entrypoint /bin/sh api -c "$1"
}
running_ref() { docker inspect -f '{{.Config.Image}}' "$(cid "$1")"; }
env_ref() { sed -n "s/^$1=//p" .env; }
# digests_on_disk lists the digests of a repository's local images, sorted.
digests_on_disk() { docker image ls "$prefix/$1" --digests --format '{{.Digest}}' | sort | tr '\n' ' ' | sed 's/ $//'; }
digests_of() { # role release... -> sorted digests
  local role=$1 release; shift
  for release in "$@"; do digest_of "$release" "$role"; done | sort | tr '\n' ' ' | sed 's/ $//'
}
served_header() { curl -sk -D - -o /dev/null --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/" | tr -d '\r' | tr 'A-Z' 'a-z' | grep "^$1:" || true; }
state() { echo "$(cid caddy) $(cid api) $(cid web)"; }
check_release() { # release: what .env and the containers say about the running release
  expect "api image in .env" "$(env_ref PYPX_API_IMAGE)" "$(ref "$1" api)"
  expect "web image in .env" "$(env_ref PYPX_WEB_IMAGE)" "$(ref "$1" web)"
  expect "api runs" "$(running_ref api)" "$(ref "$1" api)"
  expect "web runs" "$(running_ref web)" "$(ref "$1" web)"
  expect "api temp dir" "$(docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$(cid api)" | grep '^SQLITE_TMPDIR=' || true)" "SQLITE_TMPDIR=/data"
}

echo "--- 0. a failing first release.sh deploy returns the release the old workflow left running"
# The workflow used to start releases with their image references in its own
# environment and none in .env, which is how the first run of release.sh finds
# the stack. The rollback target is then the running release, not :latest. The
# host also holds the old Caddyfile, which deploy.yml saves with --keep-config
# before it copies the release's Caddyfile in, and an api_data volume that the
# ownership step has not touched: that step stops the api, so a release that
# then fails must bring the old one back.
expect "image references in .env" "$(env_ref PYPX_API_IMAGE)$(env_ref PYPX_WEB_IMAGE)" ""
# A host that has no config yet has nothing to keep, and must not fail the deploy.
mkdir "$work/bare" && cp release.sh "$work/bare/"
(cd "$work/bare" && bash release.sh --keep-config >> "$log" 2>&1) && pass "--keep-config exits 0 on a host without config" || fail "--keep-config failed on a host without config"
expect "nothing saved without config" "$(ls -A "$work/bare/.applied" 2>/dev/null | wc -l | tr -d ' ')" 0
cp Caddyfile "$work/Caddyfile.new"
python3 - <<'PY'
p = "Caddyfile"
s = open(p).read()
open(p, "w").write(s.replace("        -Server\n", "        -Server\n        X-Release-Test old\n", 1))
PY
echo "=== compose up v0 (as the old workflow did)" >> "$log"
if PYPX_API_IMAGE=$(ref v0 api) PYPX_WEB_IMAGE=$(ref v0 web) compose up -d --wait --wait-timeout 180 >> "$log" 2>&1; then
  pass "v0 started without references in .env"
else
  fail "v0 did not start"; echo "stack did not start; see $log" >&2; cat "$log" >&2; exit 1
fi
caddy_0=$(cid caddy)
# Caddy reports healthy before its first certificate is ready, and release.sh
# retries its probe for that reason; this first read has no such retry.
for _ in $(seq 1 30); do
  curl -fsk --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/" >/dev/null 2>&1 && break
  sleep 1
done
expect "old Caddyfile served" "$(served_header x-release-test)" "x-release-test: old"
bash release.sh --keep-config >> "$log" 2>&1 && pass "--keep-config exits 0" || fail "--keep-config failed"
expect "old Caddyfile saved" "$(grep -c 'X-Release-Test old' .applied/Caddyfile || true)" 1
# deploy.yml copies the release's Caddyfile in next.
cp "$work/Caddyfile.new" Caddyfile
expect "marker before the release" "$(as_root 'test -e /data/.owned-by-10001 && echo present || echo absent')" absent
if deploy v3; then fail "release.sh v3 exited 0"; else pass "release.sh v3 exits non-zero"; fi
check_release v0
expect "api health" "$(docker inspect -f '{{.State.Health.Status}}' "$(cid api)")" healthy
expect "caddy container unchanged" "$(cid caddy)" "$caddy_0"
expect "api digests on disk" "$(digests_on_disk api)" "$(digests_of api v0)"
expect "ownership step ran before the failure" "$(as_root 'test -e /data/.owned-by-10001 && echo present || echo absent')" present
expect "old Caddyfile restored on disk" "$(grep -c 'X-Release-Test old' Caddyfile || true)" 1
expect "old Caddyfile served through Caddy" "$(served_header x-release-test)" "x-release-test: old"
curl -fsk --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/api/health" >/dev/null && pass "public /api/health serves after rollback" || fail "public /api/health down after rollback"

echo "--- 1. first good deploy of v1"
cp "$work/Caddyfile.new" Caddyfile
if deploy v1; then pass "release.sh v1 exits 0"; else fail "release.sh v1 failed"; echo "first deploy failed; see $log" >&2; cat "$log" >&2; exit 1; fi
check_release v1
expect "new Caddyfile served" "$(served_header x-release-test)" ""
read -r caddy_1 api_1 web_1 <<< "$(state)"
caddy_started=$(docker inspect -f '{{.State.StartedAt}}' "$caddy_1")
# A release that has passed owns .applied; --keep-config must not replace it.
cp Caddyfile "$work/Caddyfile.passed"
echo "# stray" >> Caddyfile
bash release.sh --keep-config >> "$log" 2>&1
expect "passed config kept by --keep-config" "$(grep -c stray .applied/Caddyfile || true)" 0
cp "$work/Caddyfile.passed" Caddyfile

echo "--- 2. good upgrade to v2 recreates only api and web"
if deploy v2; then pass "release.sh v2 exits 0"; else fail "release.sh v2 failed"; fi
check_release v2
read -r caddy_2 api_2 web_2 <<< "$(state)"
expect "caddy container unchanged" "$caddy_2" "$caddy_1"
expect "caddy not restarted" "$(docker inspect -f '{{.State.StartedAt}}' "$caddy_2")" "$caddy_started"
[ "$api_2" != "$api_1" ] && pass "api container replaced" || fail "api container was not replaced"
[ "$web_2" != "$web_1" ] && pass "web container replaced" || fail "web container was not replaced"
expect "api digests on disk" "$(digests_on_disk api)" "$(digests_of api v1 v2)"

echo "--- 3. api that never turns healthy (v3) rolls back to v2"
if deploy v3; then fail "release.sh v3 exited 0"; else pass "release.sh v3 exits non-zero"; fi
check_release v2
expect "api health" "$(docker inspect -f '{{.State.Health.Status}}' "$(cid api)")" healthy
expect "caddy container unchanged" "$(cid caddy)" "$caddy_1"
expect "api digests on disk" "$(digests_on_disk api)" "$(digests_of api v1 v2)"
curl -fsk --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/api/health" >/dev/null && pass "public /api/health serves after rollback" || fail "public /api/health down after rollback"

echo "--- 4. api healthy but search fails through Caddy (v4) rolls back to v2"
if deploy v4; then fail "release.sh v4 exited 0"; else pass "release.sh v4 exits non-zero"; fi
check_release v2
curl -fsk --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/api/search?q=requests" | grep -q requests && pass "public search serves after rollback" || fail "public search down after rollback"

echo "--- 5. image missing from the registry (v99) changes nothing, and leaves the api running for the ownership step"
as_root 'rm -f /data/.owned-by-10001'
before=$(state)
api_started=$(started_at api)
# deploy.yml copies the new Caddyfile in before it runs release.sh.
echo "# copied in by the workflow" >> Caddyfile
if deploy v99; then fail "release.sh v99 exited 0"; else pass "release.sh v99 exits non-zero"; fi
check_release v2
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "api running" "$(docker inspect -f '{{.State.Status}}' "$(cid api)")" running
expect "ownership step not run" "$(as_root 'test -e /data/.owned-by-10001 && echo present || echo absent')" absent
expect "Caddyfile of the last good release restored" "$(grep -c 'copied in by the workflow' Caddyfile || true)" 0

echo "--- 6. changed Caddyfile is reloaded without restarting Caddy"
python3 - <<'PY'
p = "Caddyfile"
s = open(p).read()
open(p, "w").write(s.replace("        -Server\n", "        -Server\n        X-Release-Test changed\n", 1))
PY
if deploy v5; then pass "release.sh v5 exits 0"; else fail "release.sh v5 failed"; fi
check_release v5
expect "served header" "$(served_header x-release-test)" "x-release-test: changed"
expect "caddy container unchanged" "$(cid caddy)" "$caddy_1"
expect "caddy not restarted" "$(docker inspect -f '{{.State.StartedAt}}' "$(cid caddy)")" "$caddy_started"
expect "api digests on disk" "$(digests_on_disk api)" "$(digests_of api v2 v5)"

echo "--- 7. a rollback restores the previous Caddyfile"
python3 - <<'PY'
p = "Caddyfile"
s = open(p).read()
open(p, "w").write(s.replace("X-Release-Test changed", "X-Release-Test second"))
PY
if deploy v6; then fail "release.sh v6 exited 0"; else pass "release.sh v6 exits non-zero"; fi
check_release v5
expect "served header" "$(served_header x-release-test)" "x-release-test: changed"
expect "Caddyfile on disk" "$(grep -c 'second' Caddyfile || true)" 0
expect "api digests on disk" "$(digests_on_disk api)" "$(digests_of api v2 v5)"

echo "--- 8. only the running and the previous release stay on disk"
if deploy v7; then pass "release.sh v7 exits 0"; else fail "release.sh v7 failed"; fi
check_release v7
expect "api digests on disk" "$(digests_on_disk api)" "$(digests_of api v5 v7)"
expect "web digests on disk" "$(digests_on_disk web)" "$(digests_of web v5 v7)"

echo "--- 9. a release that rewrites the search index and fails gets the index it found back"
as_root 'cd /data && echo pre-index > pypx.db-search && echo pre-wal > pypx.db-search-wal && echo pre-shm > pypx.db-search-shm && chown 10001:10001 pypx.db-search pypx.db-search-wal pypx.db-search-shm'
index_now() { as_root 'cd /data && cat pypx.db-search pypx.db-search-wal pypx.db-search-shm | tr "\n" " "'; }
copy_now() { as_root 'test -e /data/.search-rollback && echo present || echo absent'; }
if deploy v8; then fail "release.sh v8 exited 0"; else pass "release.sh v8 exits non-zero"; fi
check_release v7
expect "search index after the rollback" "$(index_now)" "pre-index pre-wal pre-shm "
expect "owner of the restored index" "$(as_root 'stat -c %u /data/pypx.db-search /data/pypx.db-search-wal')" "$(printf '10001\n10001')"
expect "index copy removed" "$(copy_now)" absent
expect "ownership step ran" "$(as_root 'test -e /data/.owned-by-10001 && echo present || echo absent')" present
curl -fsk --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/api/search?q=requests" | grep -q requests && pass "public search serves after rollback" || fail "public search down after rollback"

echo "--- 10. a release that rewrites the search index and passes keeps it and leaves no copy"
if deploy v9; then pass "release.sh v9 exits 0"; else fail "release.sh v9 failed"; fi
check_release v9
expect "search index of the new release" "$(index_now)" "converted by v9 wal-v9 pre-shm "
expect "index copy removed" "$(copy_now)" absent

echo "--- 11. no room for the index copy fails the release before anything stops"
before=$(state)
api_started=$(started_at api)
if INDEX_FLOOR_MB=1000000000 deploy v10; then fail "release.sh v10 exited 0"; else pass "release.sh v10 exits non-zero"; fi
check_release v9
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "search index untouched" "$(index_now)" "converted by v9 wal-v9 pre-shm "
expect "index copy absent" "$(copy_now)" absent
expect "room named in the log" "$(grep -c 'No room on the api_data volume' "$log" || true)" 1

echo "--- 12. a release that keeps the api image does not copy the index"
# Compose recreates the api anyway, because .env, which the api reads, changes
# with the web image; what the unchanged api image saves is the copy.
copies=$(grep -c 'Saved the search index' "$log" || true)
if deploy v10 v9; then pass "release.sh v10 with api v9 exits 0"; else fail "release.sh v10 with api v9 failed"; fi
expect "web image in .env" "$(env_ref PYPX_WEB_IMAGE)" "$(ref v10 web)"
expect "api image in .env" "$(env_ref PYPX_API_IMAGE)" "$(ref v9 api)"
expect "web runs" "$(running_ref web)" "$(ref v10 web)"
expect "no index copy made" "$(grep -c 'Saved the search index' "$log" || true)" "$copies"
expect "search index untouched" "$(index_now)" "converted by v9 wal-v9 pre-shm "

echo
echo "release log: $log"
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed" >&2
  exit 1
fi
echo "all checks passed"

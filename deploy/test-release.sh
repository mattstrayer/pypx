#!/usr/bin/env bash
# Exercises deploy/release.sh against deploy/docker-compose.prod.yml and the
# real Caddyfile on this machine, with throwaway stand-ins for the api and web
# images served from a local registry, and checks the deploy and rollback
# behaviour:
#
#   - a failing first release over a stack the old workflow started, which has
#     no image override, returns the release that was running, under the
#     Caddyfile that was on the host before the release copied its own in
#   - a good release replaces api and web and leaves Caddy running untouched
#   - an api that never turns healthy is rolled back to the previous release
#   - an api that is healthy but fails the public probe is rolled back
#   - an image missing from the registry changes nothing, config files included,
#     and does not stop the api
#   - a changed Caddyfile is reloaded, and a rollback restores the old one
#   - a release that rewrites the search index and fails is rolled back with the
#     index it found, and one that passes leaves no copy behind
#   - a volume without room for the index copy fails the release before anything
#     stops, and a release that keeps the api image leaves the api container
#     alone and makes no copy
#   - a compose file that hard-codes :latest, as the first releases' did, runs
#     the selected images on a deploy and on its rollback
#   - a release whose files cannot be written changes nothing; one that cannot
#     be recorded after it passed is rolled back; a rollback that cannot put the
#     image references back starts the previous api again
#   - a rollback that cannot put the compose file and Caddyfile back restores no
#     index and recreates nothing, and no release starts over the copy it leaves;
#     the recovery commands of the docs run over the states a failed rollback
#     leaves: no index copy, an unfinished one, a complete one, one of an index
#     that did not exist, and a restore whose first file fails to copy
#   - a cleanup that fails after a release passed is not taken for a failed
#     rollback by the next release, and a next release that cannot remove what it
#     left puts the recorded files back
#   - a complete index copy left by an earlier release is never replaced, and no
#     release starts over it, whether or not it keeps the api image
#   - a release's cache phase runs while the previous api serves, and one that
#     fails leaves that api running untouched; an image from before the phases
#     prepares in one command after the api stopped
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

compose_files=docker-compose.yml:docker-compose.test.yml:docker-compose.override.yml

cleanup() {
  [ -n "${HARNESS_LOG:-}" ] && [ -f "$work/release.log" ] && cp "$work/release.log" "$HARNESS_LOG"
  if [ -d "$work/stack" ]; then
    (cd "$work/stack" && COMPOSE_PROJECT_NAME=$project COMPOSE_FILE=$compose_files \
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
# STOP_AT_FIRST_FAILURE=1 ends the run at the first failed check, which is all a
# run against a deliberately broken release.sh needs to show it is caught.
fail() { echo "FAIL  $1" >&2; failures=$((failures + 1)); [ "${STOP_AT_FIRST_FAILURE:-}" != 1 ] || exit 1; }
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
# A converting image must have a complete backup before it writes and must
# finish the one-off conversion before its server starts. Its cache phase must
# run while the previous api serves, and its search phase, or the one command of
# an image from before the phases, after that api stopped. The name api reaches
# only the service's own container, not this one-off.
cat > "$work/build/prepare.sh" <<'SCRIPT'
#!/bin/sh
set -eu
test "$1" = prepare-databases
cd /data
api_up() { wget -q -T 3 -O /dev/null http://api:8080/api/health; }
case "$#:${2:-}" in
  2:cache)
    api_up
    test ! -e .fail-prepare-cache
    echo "cache phase of $TEST_RELEASE ran while the previous api served"
    exit 0 ;;
  2:search|1:) ;;
  *) exit 64 ;;
esac
if api_up; then echo "the previous api still serves" >&2; exit 1; fi
test -f .search-rollback/complete
cmp pypx.db-search .search-rollback/pypx.db-search
printf 'converted by %s\n' "$TEST_RELEASE" > pypx.db-search
printf 'wal-%s\n' "$TEST_RELEASE" > pypx.db-search-wal
test ! -e .fail-prepare
SCRIPT
chmod +x "$work/build/prepare.sh"
caddy_image=$(sed -n 's/^ *image: \(caddy:.*\)$/\1/p' "$repo/deploy/docker-compose.prod.yml")
cat > "$work/build/Dockerfile" <<DOCKERFILE
FROM $caddy_image
ARG ROLE
ARG MODE
ARG RELEASE
ARG PREPARE
LABEL $test_label io.pypx.prepare-databases=\$PREPARE
ENV TEST_RELEASE=\$RELEASE
COPY prepare.sh /pypx-api
RUN mkdir -p /www/api \\
 && echo "\$RELEASE" > /www/release \\
 && echo '{"status":"ok"}' > /www/api/health \\
 && echo '{"results":[{"name":"requests"}]}' > /www/api/search \\
 && echo '<html>pypx</html>' > /www/index.html
RUN if [ "\$MODE" = nosearch ] || [ "\$MODE" = convert-fail ]; then rm /www/api/search; fi \\
 && if [ "\$MODE" = nocmp ]; then rm "\$(command -v cmp)"; fi \\
 && if [ "\$ROLE" = api ]; then port=8080; else port=3000; fi \\
 && echo "exec caddy file-server --listen :\$port --root /www" > /start.sh \\
 && if [ "\$MODE" = dead ]; then echo 'exec sleep 100000' > /start.sh; fi \\
 && if [ "\$MODE" = convert ] || [ "\$MODE" = convert-fail ] || [ "\$MODE" = convert-v1 ]; then \\
      printf 'grep -qx "converted by %s" /data/pypx.db-search || exit 1\\n' "\$RELEASE" | cat - /start.sh > /start.new \\
      && mv /start.new /start.sh; fi
# The production api image runs as uid 10001, so a stand-in that writes the
# volume must too.
USER 10001:10001
ENTRYPOINT []
CMD ["sh", "/start.sh"]
DOCKERFILE

# publish builds one image, pushes it and forgets the local copy, so that the
# deploy has to pull it by digest. The reference is saved in $work/refs.
publish() { # release role mode
  local release=$1 role=$2 mode=$3 digest prepare=0
  case "$mode" in convert|convert-fail) prepare=2 ;; convert-v1) prepare=1 ;; esac
  docker build -q --build-arg ROLE="$role" --build-arg MODE="$mode" --build-arg RELEASE="$release" --build-arg PREPARE="$prepare" \
    -t "$prefix/$role:$release" "$work/build" >/dev/null
  digest=$(docker push "$prefix/$role:$release" 2>&1 | sed -n 's/.*digest: \(sha256:[0-9a-f]*\).*/\1/p')
  [ -n "$digest" ] || { echo "push of $role $release gave no digest" >&2; exit 2; }
  docker image rm "$prefix/$role:$release" >/dev/null
  echo "$prefix/$role@$digest" > "$work/refs/$release.$role"
}
ref() { cat "$work/refs/$1.$2"; } # release role
digest_of() { local r; r=$(ref "$1" "$2"); echo "${r#*@}"; }

# What each release's api image does. v99 is never published: it stands for an
# image missing from the registry. The convert modes rewrite the search index
# in the preparation command before they start; convert-fail then fails the
# search probe, convert passes, and convert-v1 passes as an image from before the
# cache and search phases. nocmp is an image whose tools cannot compare the index
# copy the script makes from it.
api_mode() {
  case "$1" in
    v3) echo dead ;;
    v4|v6) echo nosearch ;;
    v8) echo convert-fail ;;
    v9) echo convert ;;
    v11) echo nocmp ;;
    v12) echo convert-v1 ;;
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
# latest is what a compose file that hard-codes :latest would run.
for release in v0 v1 v2 v3 v4 v5 v6 v7 v8 v9 v10 v11 v12 latest; do publish_release "$release"; done

# ---- the production compose file, Caddyfile and script under test ----
cp "$repo/deploy/docker-compose.prod.yml" "$stack/docker-compose.yml"
cp "$repo/Caddyfile" "$stack/Caddyfile"
cp "$repo/deploy/release.sh" "$stack/release.sh"
cat > "$stack/.env" <<ENV
DOMAIN=pypx.app
NUXT_APP_SECRET=$(openssl rand -hex 32)
ENV
# Production lists no compose file, so Compose loads docker-compose.override.yml
# by itself, which is where release.sh keeps the images; there is none on a host
# the old workflow deployed to. Here the test file is listed too, so the
# override is listed with it and starts empty.
echo 'services: {}' > "$stack/docker-compose.override.yml"
# Only host ports change; every other setting is the production file's. With
# HARNESS_FAST=1 the health checks also run every few seconds instead of every
# thirty, which shortens a run from ten minutes to a few and changes no logic.
# The api gets a cp that fails on request, so that a copy on the volume can fail
# while the files around it succeed: it fails when /data/.fail-cp-of names the
# last argument of the call, and otherwise is the image's own cp.
cat > "$stack/cp-wrapper.sh" <<'WRAPPER'
#!/bin/sh
for last; do :; done
if [ -f /data/.fail-cp-of ] && [ "$last" = "$(cat /data/.fail-cp-of)" ]; then echo "cp: injected failure" >&2; exit 1; fi
exec /bin/cp "$@"
WRAPPER
chmod +x "$stack/cp-wrapper.sh"
cat > "$stack/docker-compose.test.yml" <<YAML
services:
  caddy:
    ports: !override
      - "127.0.0.1:${http_port}:80"
      - "127.0.0.1:${https_port}:443"
  api:
    volumes:
      - ./cp-wrapper.sh:/usr/local/bin/cp:ro
YAML
if [ "${HARNESS_FAST:-}" = 1 ]; then
  cat >> "$stack/docker-compose.test.yml" <<YAML
    healthcheck: {interval: 3s, timeout: 3s, retries: 3, start_period: 2s}
  web:
    healthcheck: {interval: 3s, timeout: 3s, retries: 3, start_period: 2s}
YAML
fi

export COMPOSE_PROJECT_NAME=$project COMPOSE_FILE=$compose_files
cd "$stack"
compose() { $engine "$@"; }

# Stand-ins for mv, cp and rm that fail on request, to reach a step that cannot
# fail on a healthy disk: FAIL_MV_DEST (or FAIL_CP_DEST, FAIL_RM_DEST) names the
# last argument of the call, FAIL_MV_FROM (FAIL_CP_FROM, FAIL_RM_FROM) the call
# of the run, counting from one, at which it starts to fail.
mkdir "$work/shim"
for tool in mv cp rm; do
  upper=$(echo "$tool" | tr a-z A-Z)
  cat > "$work/shim/$tool" <<SHIM
#!/bin/sh
for dest; do :; done
if [ "\$dest" = "\${FAIL_${upper}_DEST:-}" ]; then
  n=\$(cat "$work/$tool-count" 2>/dev/null || echo 0)
  n=\$((n + 1))
  echo "\$n" > "$work/$tool-count"
  if [ "\$n" -ge "\${FAIL_${upper}_FROM:-1}" ]; then echo "$tool: injected failure" >&2; exit 1; fi
fi
exec $(command -v "$tool") "\$@"
SHIM
  chmod +x "$work/shim/$tool"
done

deploy() { # release [release whose api image to run]; output appended to $log, status returned
  echo "=== release.sh $1" >> "$log"
  local status=0
  rm -f "$work"/mv-count "$work"/cp-count "$work"/rm-count
  PATH="$work/shim:$PATH" PYPX_API_IMAGE=$(ref "${2:-$1}" api) PYPX_WEB_IMAGE=$(ref "$1" web) COMPOSE_COMMAND=$engine \
    IMAGE_PREFIX=$prefix PROBE_PORT=$https_port PROBE_LOCAL_CA=$work/caddy-ca.pem \
    bash release.sh "$1" >> "$log" 2>&1 || status=$?
  return $status
}
cid() { compose ps -q "$1"; }
started_at() { docker inspect -f '{{.State.StartedAt}}' "$(cid "$1")"; }
# as_root runs a script on the data volume as root from the running api image.
as_root() {
  PYPX_API_IMAGE=$(docker inspect -f '{{.Config.Image}}' "$(compose ps -aq api | head -n 1)" 2>/dev/null || true) compose run --rm --no-deps -T --user 0 \
    --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --entrypoint /bin/sh api -c "$1"
}
running_ref() { docker inspect -f '{{.Config.Image}}' "$(cid "$1")"; }
# applied_now is the directory that holds the config of the last release that passed.
applied_now() { echo ".applied/$(cat .applied/current)"; }
# recorded names that directory and fingerprints the pair of files in it.
recorded() { echo "$(cat .applied/current) $(cat "$(applied_now)/docker-compose.yml" "$(applied_now)/Caddyfile" | cksum)"; }
# override_ref reads the image the override file pins a service to.
override_ref() { sed -n "/^  $1:\$/{n;s/^    image: //p;}" docker-compose.override.yml; }
# digests_on_disk lists the digests of a repository's local images, sorted.
digests_on_disk() { docker image ls "$prefix/$1" --digests --format '{{.Digest}}' | sort | tr '\n' ' ' | sed 's/ $//'; }
digests_of() { # role release... -> sorted digests
  local role=$1 release; shift
  for release in "$@"; do digest_of "$release" "$role"; done | sort | tr '\n' ' ' | sed 's/ $//'
}
served_header() { curl -sk -D - -o /dev/null --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/" | tr -d '\r' | tr 'A-Z' 'a-z' | grep "^$1:" || true; }
state() { echo "$(cid caddy) $(cid api) $(cid web)"; }
check_release() { # release: what the override file and the containers say about the running release
  expect "api image in the override file" "$(override_ref api)" "$(ref "$1" api)"
  expect "web image in the override file" "$(override_ref web)" "$(ref "$1" web)"
  expect "image references in .env" "$(grep -c '^PYPX_.*_IMAGE=' .env || true)" 0
  expect "image references in the api's environment" "$(docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$(cid api)" | grep -c '^PYPX_.*_IMAGE=' || true)" 0
  expect "api runs" "$(running_ref api)" "$(ref "$1" api)"
  expect "web runs" "$(running_ref web)" "$(ref "$1" web)"
  expect "api temp dir" "$(docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$(cid api)" | grep '^SQLITE_TMPDIR=' || true)" "SQLITE_TMPDIR=/data"
}

# make_candidate_config marks both files, so that a rollback which restored only
# one of them, or neither, shows.
make_candidate_config() {
  echo "# candidate compose file" >> docker-compose.yml
  python3 - <<'PY'
p = "Caddyfile"
s = open(p).read()
open(p, "w").write(s.replace("X-Release-Test changed", "X-Release-Test candidate", 1))
PY
}
# docs_block prints the command block of docs/architecture/deployment.md whose
# first line matches the pattern. Point the public health check at the local
# stack and trust its test CA so recovery never checks the live site.
docs_block() { # pattern of the block's first line
  awk -v start="$1" '$0 ~ start {on=1} on && /^```/ {exit} on {print}' "$repo/docs/architecture/deployment.md" |
    sed -e "s|^cd /opt/pypx|cd \"$stack\"|" -e "s|docker compose|$engine|g" \
      -e "s| https://pypx.app/api/health| --cacert \"$work/caddy-ca.pem\" --resolve pypx.app:$https_port:127.0.0.1 https://pypx.app:$https_port/api/health|"
}
run_docs_block() { # description, pattern
  local block
  block=$(docs_block "$2")
  [ -n "$block" ] || { echo "$1 not found in the docs" >&2; return 99; }
  echo "=== $1 of the docs" >> "$log"
  bash -c "$block" >> "$log" 2>&1
}
recover() { run_docs_block "recovery commands" '^cd /opt/pypx &&$'; }
clear_copy() { run_docs_block "command that removes the index copy" '^cd /opt/pypx && docker compose run'; }

echo "--- 0. a failing first release.sh deploy returns the release the old workflow left running"
# The workflow used to start releases with their image references in its own
# environment and no override file, which is how the first run of release.sh
# finds the stack. The rollback target is then the running release, not :latest. The
# host also holds the old Caddyfile, which deploy.yml saves with --keep-config
# before it copies the release's Caddyfile in. A release that then fails must
# bring the old api back.
expect "image references in the override file" "$(override_ref api)$(override_ref web)" ""
# A host that has no config yet has nothing to keep, and must not fail the deploy.
mkdir "$work/bare" && cp release.sh "$work/bare/"
(cd "$work/bare" && bash release.sh --keep-config >> "$log" 2>&1) && pass "--keep-config exits 0 on a host without config" || fail "--keep-config failed on a host without config"
expect "nothing saved without config" "$(ls -A "$work/bare/.applied" 2>/dev/null | wc -l | tr -d ' ')" 0
# Saving the first config ends with one rename. A save that fails before it names
# nothing, and a copy that stopped half way is never taken for a saved one.
mkdir "$work/bare2" && cp release.sh docker-compose.yml Caddyfile "$work/bare2/"
rm -f "$work/mv-count"
(cd "$work/bare2" && PATH="$work/shim:$PATH" FAIL_MV_DEST=.applied/current bash release.sh --keep-config >> "$log" 2>&1) && fail "--keep-config exited 0 when its save failed" || pass "--keep-config exits non-zero when its save fails"
expect "no saved config after a failed save" "$(ls "$work/bare2/.applied/current" 2>/dev/null | wc -l | tr -d ' ')" 0
mkdir -p "$work/bare2/.applied/config.1.1" && : > "$work/bare2/.applied/config.1.1/Caddyfile"
(cd "$work/bare2" && bash release.sh --keep-config >> "$log" 2>&1) && pass "--keep-config saves once the failure is gone" || fail "--keep-config failed after a failed save"
saved=$work/bare2/.applied/$(cat "$work/bare2/.applied/current" 2>/dev/null)
expect "saved Caddyfile is whole" "$(cmp "$work/bare2/Caddyfile" "$saved/Caddyfile" >/dev/null 2>&1 && echo same || echo different)" same
expect "saved compose file is whole" "$(cmp "$work/bare2/docker-compose.yml" "$saved/docker-compose.yml" >/dev/null 2>&1 && echo same || echo different)" same
expect "copies left half way removed" "$(ls "$work/bare2/.applied" | grep -c '^config\.' || true)" 1
cp Caddyfile "$work/Caddyfile.new"
python3 - <<'PY'
p = "Caddyfile"
s = open(p).read()
open(p, "w").write(s.replace("        -Server\n", "        -Server\n        X-Release-Test old\n", 1))
PY
echo "=== compose up v0 (as the old workflow did)" >> "$log"
if PYPX_API_IMAGE=$(ref v0 api) PYPX_WEB_IMAGE=$(ref v0 web) compose up -d --wait --wait-timeout 180 >> "$log" 2>&1; then
  pass "v0 started without an image override"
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
compose cp caddy:/data/caddy/pki/authorities/local/root.crt "$work/caddy-ca.pem"
bash release.sh --keep-config >> "$log" 2>&1 && pass "--keep-config exits 0" || fail "--keep-config failed"
expect "old Caddyfile saved" "$(grep -c 'X-Release-Test old' "$(applied_now)/Caddyfile" || true)" 1
# deploy.yml copies the release's Caddyfile in next.
cp "$work/Caddyfile.new" Caddyfile
if deploy v3; then fail "release.sh v3 exited 0"; else pass "release.sh v3 exits non-zero"; fi
check_release v0
expect "api health" "$(docker inspect -f '{{.State.Health.Status}}' "$(cid api)")" healthy
expect "caddy container unchanged" "$(cid caddy)" "$caddy_0"
expect "api digests on disk" "$(digests_on_disk api)" "$(digests_of api v0)"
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
expect "passed config kept by --keep-config" "$(grep -c stray "$(applied_now)/Caddyfile" || true)" 0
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

echo "--- 5. image missing from the registry (v99) changes nothing, and leaves the api running"
before=$(state)
api_started=$(started_at api)
# deploy.yml copies the new Caddyfile in before it runs release.sh.
echo "# copied in by the workflow" >> Caddyfile
if deploy v99; then fail "release.sh v99 exited 0"; else pass "release.sh v99 exits non-zero"; fi
check_release v2
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "api running" "$(docker inspect -f '{{.State.Status}}' "$(cid api)")" running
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
# The failed v1.5.4 deploy must keep its rollback protection when conversion
# moves out of server startup, including when preparation fails after a write.
api_before_prepare=$(cid api)
as_root 'touch /data/.fail-prepare'
if deploy v8; then fail "v8 preparation failure exited 0"; else pass "v8 preparation failure exits non-zero"; fi
expect "preparation failure does not replace the previous api" "$(cid api)" "$api_before_prepare"
check_release v7
expect "search files restored after preparation failure" "$(index_now)" "pre-index pre-wal pre-shm "
expect "index copy removed after preparation failure" "$(copy_now)" absent
as_root 'rm /data/.fail-prepare'
if deploy v8; then fail "release.sh v8 exited 0"; else pass "release.sh v8 exits non-zero"; fi
check_release v7
expect "search index after the rollback" "$(index_now)" "pre-index pre-wal pre-shm "
expect "owner of the restored index" "$(as_root 'stat -c %u /data/pypx.db-search /data/pypx.db-search-wal')" "$(printf '10001\n10001')"
expect "index copy removed" "$(copy_now)" absent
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

echo "--- 12. a release that keeps the api image leaves the api container alone"
# The two references are kept out of the api's environment, so a web-only
# release changes nothing the api's container is made from.
copies=$(grep -c 'Saved the search index' "$log" || true)
api_12=$(cid api)
api_started=$(started_at api)
if deploy v10 v9; then pass "release.sh v10 with api v9 exits 0"; else fail "release.sh v10 with api v9 failed"; fi
expect "web image in the override file" "$(override_ref web)" "$(ref v10 web)"
expect "api image in the override file" "$(override_ref api)" "$(ref v9 api)"
expect "web runs" "$(running_ref web)" "$(ref v10 web)"
expect "api runs" "$(running_ref api)" "$(ref v9 api)"
expect "api container unchanged" "$(cid api)" "$api_12"
expect "api not restarted" "$(started_at api)" "$api_started"
expect "no index copy made" "$(grep -c 'Saved the search index' "$log" || true)" "$copies"
expect "search index untouched" "$(index_now)" "converted by v9 wal-v9 pre-shm "

echo "--- 13. a compose file that hard-codes :latest still runs the selected images"
# The file a hand rollback puts back for an early release names api:latest and
# web:latest, and the registry's latest is a different release.
cp docker-compose.yml "$work/compose.prod"
python3 - "$prefix" <<'PY'
import re, sys
prefix = sys.argv[1]
s = open("docker-compose.yml").read()
s = re.sub(r"image: \$\{PYPX_API_IMAGE:-[^}]*\}", "image: " + prefix + "/api:latest", s)
s = re.sub(r"image: \$\{PYPX_WEB_IMAGE:-[^}]*\}", "image: " + prefix + "/web:latest", s)
open("docker-compose.yml", "w").write(s)
PY
expect "legacy compose file names latest" "$(grep -c "^    image: $prefix/.*:latest$" docker-compose.yml || true)" 2
# Compose started without a list of files finds the override file itself.
expect "images Compose resolves on its own" "$(unset COMPOSE_FILE; compose config --images | grep "^$prefix" | sort | tr '\n' ' ')" "$(printf '%s\n' "$(ref v10 web)" "$(ref v9 api)" | sort | tr '\n' ' ')"
if deploy v7; then pass "release.sh v7 over the legacy file exits 0"; else fail "release.sh v7 over the legacy file failed"; fi
check_release v7
expect "api digests on disk" "$(digests_on_disk api)" "$(digests_of api v7 v9)"
expect "web digests on disk" "$(digests_on_disk web)" "$(digests_of web v7 v10)"
before=$(state)
api_started=$(started_at api)
override_before=$(cat docker-compose.override.yml)
pull_failures=$(grep -c 'Could not pull the images of v99; nothing was changed' "$log" || true)
if deploy v99; then fail "release.sh v99 over the legacy file exited 0"; else pass "release.sh v99 over the legacy file exits non-zero"; fi
expect "pull failure named in the log" "$(grep -c 'Could not pull the images of v99; nothing was changed' "$log" || true)" "$((pull_failures + 1))"
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "override file untouched" "$(cat docker-compose.override.yml)" "$override_before"
if deploy v3; then fail "release.sh v3 over the legacy file exited 0"; else pass "release.sh v3 over the legacy file exits non-zero"; fi
check_release v7
expect "api health" "$(docker inspect -f '{{.State.Health.Status}}' "$(cid api)")" healthy
cp "$work/compose.prod" docker-compose.yml
cp docker-compose.yml "$(applied_now)/docker-compose.yml"

echo "--- 14. files that cannot be written change nothing"
mkdir .applied/images.new
before=$(state)
api_started=$(started_at api)
override_before=$(cat docker-compose.override.yml)
applied_before=$(recorded)
echo "# copied in by the workflow" >> Caddyfile
if deploy v10; then fail "release.sh v10 exited 0"; else pass "release.sh v10 exits non-zero"; fi
expect "nothing staged left behind" "$(ls -A .applied | grep -c 'images' || true)" 0
check_release v7
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "override file untouched" "$(cat docker-compose.override.yml)" "$override_before"
expect "recorded config untouched" "$(recorded)" "$applied_before"
expect "Caddyfile of the last good release restored" "$(grep -c 'copied in by the workflow' Caddyfile || true)" 0
expect "failure named in the log" "$(grep -c 'Could not write the files of v10; nothing was changed' "$log" || true)" 1
# When the references of the release that failed cannot be taken back out, the
# saved ones stay for a hand repair: here the room check fails once v10's
# references are in place, and the rename that undoes them fails.
if INDEX_FLOOR_MB=1000000000 FAIL_MV_DEST=docker-compose.override.yml FAIL_MV_FROM=2 deploy v10; then fail "release.sh v10 exited 0"; else pass "release.sh v10 exits non-zero when its references cannot be taken back"; fi
expect "saved references kept" "$(sed -n 's/^    image: //p' .applied/images.previous | tr '\n' ' ')" "$(printf '%s %s ' "$(ref v7 api)" "$(ref v7 web)")"
expect "override file names the release that failed" "$(override_ref api)" "$(ref v10 api)"
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
# No index copy exists, so the commands must leave the index and the running api alone.
index_before=$(index_now)
if recover; then pass "recovery commands of the docs run with no copy of the index"; else fail "recovery commands of the docs failed with no copy of the index"; fi
check_release v7
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "saved references removed" "$(ls .applied | grep -c images || true)" 0
expect "search index untouched" "$(index_now)" "$index_before"

echo "--- 15. a release that passes but cannot be recorded is rolled back to the last good pair of files"
# Both files differ from the last good ones, so a rollback that restored only one
# of them would show.
applied_before=$(recorded)
make_candidate_config
if FAIL_MV_DEST=.applied/current deploy v10; then fail "release.sh v10 exited 0"; else pass "release.sh v10 exits non-zero"; fi
check_release v7
expect "api health" "$(docker inspect -f '{{.State.Health.Status}}' "$(cid api)")" healthy
expect "recorded config untouched" "$(recorded)" "$applied_before"
expect "compose file of the last good release restored" "$(grep -c 'candidate compose file' docker-compose.yml || true)" 0
expect "Caddyfile of the last good release restored" "$(grep -c 'candidate' Caddyfile || true)" 0
expect "last good Caddyfile served again" "$(served_header x-release-test)" "x-release-test: changed"
expect "nothing staged left behind" "$(ls -A .applied | grep -c 'current\.new\|images' || true)" 0
expect "failure named in the log" "$(grep -c 'Could not record v10 as the release that passed' "$log" || true)" 1
curl -fsk --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/api/search?q=requests" | grep -q requests && pass "public search serves after rollback" || fail "public search down after rollback"

echo "--- 16. a rollback that cannot put the image references back starts the previous api"
# v11's api image cannot compare files, so the index copy fails after the api
# was stopped; the rename that puts v7's references back then fails too.
api_16=$(cid api)
if FAIL_MV_DEST=docker-compose.override.yml FAIL_MV_FROM=2 deploy v11; then fail "release.sh v11 exited 0"; else pass "release.sh v11 exits non-zero"; fi
expect "rollback reported as failed" "$(grep -c 'Rollback failed; manual intervention required' "$log" || true)" 1
expect "api container is the previous one" "$(cid api)" "$api_16"
expect "api running" "$(docker inspect -f '{{.State.Status}}' "$(cid api)")" running
expect "api runs" "$(running_ref api)" "$(ref v7 api)"
curl -fsk --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/api/health" >/dev/null && pass "public /api/health serves" || fail "public /api/health down"
expect "previous references kept for a hand repair" "$(sed -n 's/^    image: //p' .applied/images.previous | tr '\n' ' ')" "$(printf '%s %s ' "$(ref v7 api)" "$(ref v7 web)")"
# A retry before the repair would take the release that failed for the previous
# one, and would overwrite the only record of the references that worked, even
# when it keeps the api image that failed.
refs_before=$(cat .applied/images.previous)
override_before=$(cat docker-compose.override.yml)
before=$(state)
api_started=$(started_at api)
if deploy v10; then fail "release.sh v10 exited 0 over an unfinished rollback"; else pass "release.sh v10 is refused over an unfinished rollback"; fi
if deploy v10 v11; then fail "release.sh v10 with the failed api exited 0 over an unfinished rollback"; else pass "release.sh v10 with the failed api image is refused over an unfinished rollback"; fi
expect "saved references untouched" "$(cat .applied/images.previous)" "$refs_before"
expect "override file untouched" "$(cat docker-compose.override.yml)" "$override_before"
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "refusals named in the log" "$(grep -c 'An earlier release did not finish rolling back' "$log" || true)" 2
# The copy the failed save left is unfinished, so the commands must not stop the
# api or touch the index.
expect "index copy unfinished" "$(as_root 'test -f /data/.search-rollback/complete && echo complete || echo unfinished')" unfinished
index_before=$(index_now)
if recover; then pass "recovery commands of the docs run with an unfinished index copy"; else fail "recovery commands of the docs failed with an unfinished index copy"; fi
check_release v7
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "search index untouched" "$(index_now)" "$index_before"
expect "unfinished copy removed" "$(copy_now)" absent
curl -fsk --resolve "pypx.app:$https_port:127.0.0.1" "https://pypx.app:$https_port/api/health" >/dev/null && pass "public /api/health serves after the recovery" || fail "public /api/health down after the recovery"

echo "--- 17. a complete index copy left by an earlier release is never replaced"
as_root 'mkdir /data/.search-rollback && echo precious > /data/.search-rollback/pypx.db-search && touch /data/.search-rollback/complete'
before=$(state)
api_started=$(started_at api)
override_before=$(cat docker-compose.override.yml)
if deploy v10; then fail "release.sh v10 exited 0"; else pass "release.sh v10 exits non-zero"; fi
check_release v7
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "override file untouched" "$(cat docker-compose.override.yml)" "$override_before"
expect "earlier copy kept" "$(as_root 'cat /data/.search-rollback/pypx.db-search')" precious
expect "earlier copy named in the log" "$(grep -c 'The search index of an earlier release is still in /data/.search-rollback' "$log" || true)" 1
# A web-only release is refused too: the api image in the override file may be
# an older one than the index on the volume.
before=$(state)
if deploy v10 v7; then fail "release.sh v10 with the api image kept exited 0"; else pass "release.sh v10 with the api image kept is refused"; fi
expect "containers untouched" "$(state)" "$before"
expect "earlier copy kept" "$(as_root 'cat /data/.search-rollback/pypx.db-search')" precious
if clear_copy; then pass "command of the docs that removes the copy runs in a fresh shell"; else fail "command of the docs that removes the copy failed"; fi
expect "index copy removed" "$(copy_now)" absent
if deploy v10; then pass "release.sh v10 exits 0 once the copy is gone"; else fail "release.sh v10 failed once the copy was gone"; fi
check_release v10
expect "index copy removed" "$(copy_now)" absent

echo "--- 18. a rollback that cannot put the compose file and Caddyfile back restores no index and recreates nothing"
# The stand-in cp fails on the compose file, which only the rollback copies into
# place. The files on the host then stay the candidate's, so the rollback must
# not run Compose under them, and must start the containers it stopped by id.
make_candidate_config
api_18=$(cid api)
failed_18=$(grep -c 'Rollback failed; manual intervention required' "$log" || true)
rolled_18=$(grep -c 'Rolled back to api' "$log" || true)
if FAIL_CP_DEST=docker-compose.yml deploy v11; then fail "release.sh v11 exited 0"; else pass "release.sh v11 exits non-zero when its files cannot be put back"; fi
expect "rollback reported as failed" "$(grep -c 'Rollback failed; manual intervention required' "$log" || true)" "$((failed_18 + 1))"
expect "no rollback reported as done" "$(grep -c 'Rolled back to api' "$log" || true)" "$rolled_18"
expect "files named in the log" "$(grep -c 'may not be those of the previous release' "$log" || true)" 1
expect "compose file left as the failed release had it" "$(grep -c 'candidate compose file' docker-compose.yml || true)" 1
expect "api container is the previous one" "$(cid api)" "$api_18"
expect "api running" "$(docker inspect -f '{{.State.Status}}' "$(cid api)")" running
check_release v10
index_before=$(index_now)
api_started=$(started_at api)
# The copy the failed save left is unfinished, so recovery leaves the index alone.
if recover; then pass "recovery commands of the docs run after a rollback that could not put the files back"; else fail "recovery commands of the docs failed after a rollback that could not put the files back"; fi
expect "compose file of the last good release restored" "$(grep -c 'candidate compose file' docker-compose.yml || true)" 0
expect "Caddyfile of the last good release restored" "$(grep -c 'candidate' Caddyfile || true)" 0
expect "last good Caddyfile served again" "$(served_header x-release-test)" "x-release-test: changed"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "search index untouched" "$(index_now)" "$index_before"
expect "index copy removed" "$(copy_now)" absent
check_release v10

# Here the api was recreated by the release before the rollback began, so there is
# no previous container to start: the release stays as it is, and the index copy
# is kept for the recovery commands.
make_candidate_config
failed_18=$(grep -c 'Rollback failed; manual intervention required' "$log" || true)
restored_18=$(grep -c 'Put back the search index saved before this release' "$log" || true)
if FAIL_CP_DEST=docker-compose.yml deploy v8; then fail "release.sh v8 exited 0"; else pass "release.sh v8 exits non-zero when its files cannot be put back"; fi
expect "rollback reported as failed" "$(grep -c 'Rollback failed; manual intervention required' "$log" || true)" "$((failed_18 + 1))"
expect "index not put back" "$(grep -c 'Put back the search index saved before this release' "$log" || true)" "$restored_18"
expect "search index of the failed release" "$(index_now)" "converted by v8 wal-v8 pre-shm "
expect "index copy complete" "$(as_root 'test -f /data/.search-rollback/complete && echo complete || echo unfinished')" complete
expect "api of the failed release left running" "$(running_ref api)" "$(ref v8 api)"
expect "copy kept in the log" "$(grep -c 'The search index before this release is in /data/.search-rollback' "$log" || true)" 1
# The override file names the older api again, and the api that converted the
# index still runs. A release that keeps that older api image must not start it
# on the converted index.
override_before=$(cat docker-compose.override.yml)
api_started=$(started_at api)
copy_named=$(grep -c 'The search index of an earlier release is still in /data/.search-rollback' "$log" || true)
if deploy v10; then fail "release.sh v10 exited 0 over an unresolved index copy"; else pass "release.sh v10 is refused over an unresolved index copy"; fi
expect "earlier copy named in the log" "$(grep -c 'The search index of an earlier release is still in /data/.search-rollback' "$log" || true)" "$((copy_named + 1))"
expect "api of the failed release left running" "$(running_ref api)" "$(ref v8 api)"
expect "api not restarted" "$(started_at api)" "$api_started"
expect "search index of the failed release" "$(index_now)" "converted by v8 wal-v8 pre-shm "
expect "override file untouched" "$(cat docker-compose.override.yml)" "$override_before"
expect "index copy complete" "$(as_root 'test -f /data/.search-rollback/complete && echo complete || echo unfinished')" complete
# The restore stops at the first file that does not copy. The files after it are
# not copied over the gap, the api is not started and the copy stays.
as_root 'echo pypx.db-search > /data/.fail-cp-of'
if recover; then fail "recovery commands of the docs exited 0 after a copy failed"; else pass "recovery commands of the docs stop when a copy fails"; fi
expect "index copy kept" "$(as_root 'cd /data/.search-rollback && ls | tr "\n" " "')" "complete pypx.db-search pypx.db-search-shm pypx.db-search-wal "
expect "api not started" "$(compose ps -q api | wc -l | tr -d ' ')" 0
expect "no index file restored over the gap" "$(as_root 'ls /data | grep -c "^pypx.db-search" || true')" 0
as_root 'rm -f /data/.fail-cp-of'
if recover; then pass "recovery commands of the docs run with a complete index copy"; else fail "recovery commands of the docs failed with a complete index copy"; fi
check_release v10
expect "search index put back" "$(index_now)" "$index_before"
expect "index copy removed" "$(copy_now)" absent
expect "compose file of the last good release restored" "$(grep -c 'candidate compose file' docker-compose.yml || true)" 0

# A copy made of an index that did not exist holds no index file. Putting it back
# removes the files, and the commands must not fail on the names that match nothing.
as_root 'mkdir /data/.search-rollback && touch /data/.search-rollback/complete'
if recover; then pass "recovery commands of the docs run with a complete copy that holds no index"; else fail "recovery commands of the docs failed with a complete copy that holds no index"; fi
expect "index files removed" "$(as_root 'ls /data | grep -c "^pypx.db-search" || true')" 0
expect "index copy removed" "$(copy_now)" absent
check_release v10

echo "--- 19. a cleanup that fails after a release passed does not make the next release take it for a failed one"
# The stand-in rm fails on the saved references once the release is recorded. The
# file stays, and the override file names the images of a release that passed.
if FAIL_RM_DEST=.applied/images.previous deploy v7; then pass "release.sh v7 exits 0 although its cleanup failed"; else fail "release.sh v7 failed because its cleanup did"; fi
check_release v7
expect "saved references left behind" "$(ls .applied/images.previous 2>/dev/null | wc -l | tr -d ' ')" 1
expect "recorded references are the release's" "$(cmp -s "$(applied_now)/docker-compose.override.yml" docker-compose.override.yml && echo same || echo different)" same
refused_19=$(grep -c 'An earlier release did not finish rolling back' "$log" || true)
# A release that fails now must return the one that passed, not the failed one
# the saved references name.
if deploy v3; then fail "release.sh v3 exited 0"; else pass "release.sh v3 exits non-zero"; fi
expect "release not refused" "$(grep -c 'An earlier release did not finish rolling back' "$log" || true)" "$refused_19"
check_release v7
expect "api health" "$(docker inspect -f '{{.State.Health.Status}}' "$(cid api)")" healthy
expect "saved references gone" "$(ls .applied/images.previous 2>/dev/null | wc -l | tr -d ' ')" 0
# With the file left behind again, a release that passes goes on.
if FAIL_RM_DEST=.applied/images.previous deploy v10; then pass "release.sh v10 exits 0 although its cleanup failed"; else fail "release.sh v10 failed because its cleanup did"; fi
expect "saved references left behind" "$(ls .applied/images.previous 2>/dev/null | wc -l | tr -d ' ')" 1
if deploy v7; then pass "release.sh v7 exits 0 over the references a cleanup left"; else fail "release.sh v7 was refused over the references a cleanup left"; fi
check_release v7
expect "release not refused" "$(grep -c 'An earlier release did not finish rolling back' "$log" || true)" "$refused_19"
expect "saved references gone" "$(ls .applied/images.previous 2>/dev/null | wc -l | tr -d ' ')" 0
# When the file cannot be removed on the next release either, that release has
# already had the workflow's files put in place, and must leave the recorded
# release's files where they were.
if FAIL_RM_DEST=.applied/images.previous deploy v10; then pass "release.sh v10 exits 0 although its cleanup failed"; else fail "release.sh v10 failed because its cleanup did"; fi
expect "saved references left behind" "$(ls .applied/images.previous 2>/dev/null | wc -l | tr -d ' ')" 1
applied_before=$(recorded)
before=$(state)
make_candidate_config
if FAIL_RM_DEST=.applied/images.previous deploy v7; then fail "release.sh v7 exited 0"; else pass "release.sh v7 exits non-zero when it cannot remove what the cleanup left"; fi
expect "recorded config untouched" "$(recorded)" "$applied_before"
expect "compose file of the last good release restored" "$(grep -c 'candidate compose file' docker-compose.yml || true)" 0
expect "Caddyfile of the last good release restored" "$(grep -c 'candidate' Caddyfile || true)" 0
expect "containers untouched" "$(state)" "$before"
expect "failure named in the log" "$(grep -c 'Could not remove .applied/images.previous; nothing was changed' "$log" || true)" 1
check_release v10
if deploy v7; then pass "release.sh v7 exits 0 once nothing stops the removal"; else fail "release.sh v7 failed once nothing stopped the removal"; fi
check_release v7

echo "--- 20. a failed preparation with no config restore must not start the previous api on the converted index"
as_root 'cd /data && echo before-prepare > pypx.db-search && chown 10001:10001 pypx.db-search && touch .fail-prepare'
api_20=$(cid api)
if FAIL_CP_DEST=docker-compose.yml deploy v8; then fail "v8 preparation and rollback failure exited 0"; else pass "v8 preparation and rollback failure exits non-zero"; fi
expect "previous api stays stopped on the converted index" "$(docker inspect -f '{{.State.Status}}' "$api_20")" exited
expect "complete copy of the previous index kept" "$(as_root 'test -f /data/.search-rollback/complete && cat /data/.search-rollback/pypx.db-search')" before-prepare
as_root 'rm /data/.fail-prepare'
if recover; then pass "recovery commands restore the previous release after preparation"; else fail "recovery after preparation failed"; fi
check_release v7
expect "previous index usable again" "$(as_root 'cat /data/pypx.db-search')" before-prepare
expect "index copy removed after recovery" "$(copy_now)" absent

echo "--- 21. a failed cache phase leaves the previous api serving, and a passing one runs while it serves"
as_root 'cd /data && echo pre-index > pypx.db-search && echo pre-wal > pypx.db-search-wal && echo pre-shm > pypx.db-search-shm && chown 10001:10001 pypx.db-search pypx.db-search-wal pypx.db-search-shm && touch .fail-prepare-cache'
before=$(state)
api_started=$(started_at api)
if deploy v9; then fail "release.sh v9 exited 0 when its cache phase failed"; else pass "release.sh v9 exits non-zero when its cache phase fails"; fi
check_release v7
expect "containers untouched" "$(state)" "$before"
expect "api not stopped" "$(started_at api)" "$api_started"
expect "search index untouched" "$(index_now)" "pre-index pre-wal pre-shm "
expect "no index copy made" "$(copy_now)" absent
expect "failure named in the log" "$(grep -c 'Could not prepare the cache database of v9; nothing was changed' "$log" || true)" 1
as_root 'rm /data/.fail-prepare-cache'
cache_runs=$(grep -c 'cache phase of v9 ran while the previous api served' "$log" || true)
if deploy v9; then pass "release.sh v9 exits 0"; else fail "release.sh v9 failed"; fi
check_release v9
expect "cache phase ran while the previous api served" "$(grep -c 'cache phase of v9 ran while the previous api served' "$log" || true)" "$((cache_runs + 1))"
expect "search index of the new release" "$(index_now)" "converted by v9 wal-v9 pre-shm "

echo "--- 22. an image from before the phases prepares in one command after the api stopped"
if deploy v12; then pass "release.sh v12 exits 0"; else fail "release.sh v12 failed"; fi
check_release v12
expect "no cache phase run" "$(grep -c 'cache phase of v12' "$log" || true)" 0
expect "search index of the new release" "$(index_now)" "converted by v12 wal-v12 pre-shm "

echo
echo "release log: $log"
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed" >&2
  exit 1
fi
echo "all checks passed"

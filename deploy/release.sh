#!/usr/bin/env bash
# Deploys one release on the droplet and rolls back when it does not work.
# deploy.yml copies this next to docker-compose.yml and runs it from /opt/pypx
# with the digest-pinned images it resolved for the release:
#
#   PYPX_API_IMAGE=ghcr.io/…/api@sha256:… PYPX_WEB_IMAGE=ghcr.io/…/web@sha256:… \
#     bash release.sh v1.2.3
#
# The two references are kept in /opt/pypx/.env, which docker-compose.yml reads,
# so a later `docker compose up` keeps the release that passed. The script exits
# 0 only when the new release serves traffic through Caddy. Any other exit means
# the release did not pass; the script has then put the previous images, compose
# file and Caddyfile back, and says "Rollback failed" when that did not work.
#
# Before it copies a release's compose file and Caddyfile in, deploy.yml runs
# `bash release.sh --keep-config`, which saves the ones now on the host as the
# config to roll back to when no release has passed yet.
#
# While the api image changes, the search index in the api_data volume is copied
# before the new api starts and put back by a rollback: a release can convert the
# index in place, and an older api on a converted index silently ignores every
# package it ingests. The copy needs free space on the volume, which is checked
# first; INDEX_FLOOR_MB sets the free space the volume must keep beyond it.
set -euo pipefail

applied=.applied # copy of the config that last passed every check

# keep_config saves the compose file and Caddyfile now on the host as the config
# to return to. Until a release has passed there is no other copy, and the new
# Caddyfile would stay in front of the old web image, which sets no
# Content-Security-Policy of its own. Once a release has passed, or on a host
# that has no config yet, this does nothing.
keep_config() {
  [ -f "$applied/Caddyfile" ] && return 0
  [ -f docker-compose.yml ] && [ -f Caddyfile ] || return 0
  mkdir -p "$applied"
  cp docker-compose.yml Caddyfile "$applied/"
}
if [ "${1:-}" = --keep-config ]; then keep_config; exit 0; fi

release=${1:?release name required}
new_api=${PYPX_API_IMAGE:?PYPX_API_IMAGE required}
new_web=${PYPX_WEB_IMAGE:?PYPX_WEB_IMAGE required}
# These end up in .env, which compose parses line by line.
case "$release$new_api$new_web" in
  *[!a-zA-Z0-9_.:/@-]*) echo 'Invalid release name or image reference' >&2; exit 1 ;;
esac

# Overridable so the script can be exercised against a local stack.
compose_command=${COMPOSE_COMMAND:-docker compose}
probe_host=${PROBE_HOST:-pypx.app}
probe_port=${PROBE_PORT:-443}
image_prefix=${IMAGE_PREFIX:-ghcr.io/mattstrayer/pypx}
wait_timeout=${WAIT_TIMEOUT:-180}
index_floor_mb=${INDEX_FLOOR_MB:-50} # the API reports itself unready below this much free space

compose() { $compose_command "$@"; }

env_value() { sed -n "s/^$1=//p" .env | tail -n 1; }

# set_images rewrites the image references in .env. It builds the new file
# beside .env and renames it, so a crash never leaves a half-written .env with
# its secrets. The exported copies keep a compose run in this shell in step.
set_images() {
  local api=$1 web=$2 tmp
  tmp=$(mktemp .env.XXXXXX)
  cp -p .env "$tmp"
  { awk '!/^(PYPX_API_IMAGE|PYPX_WEB_IMAGE)=/' .env
    printf 'PYPX_API_IMAGE=%s\nPYPX_WEB_IMAGE=%s\n' "$api" "$web"; } > "$tmp"
  mv "$tmp" .env
  export PYPX_API_IMAGE=$api PYPX_WEB_IMAGE=$web
}

# probe requests the public path the way Cloudflare does, through Caddy on this
# host. -k because the origin certificate is Caddy's own, not Cloudflare's: the
# probe checks routing, not the certificate. Search must name the package, so
# an empty index fails the release.
probe() {
  local path url body
  for path in / /api/health '/api/search?q=requests'; do
    url="https://${probe_host}:${probe_port}${path}"
    body=$(curl --fail --silent --show-error --insecure --max-time 15 \
      --resolve "${probe_host}:${probe_port}:127.0.0.1" "$url") || return 1
    case "$path" in
      /api/search*)
        case "$body" in *requests*) ;; *) echo "No results for requests at $path" >&2; return 1 ;; esac ;;
    esac
  done
}

# probe_settled gives Caddy and the web server a few seconds after the services
# report healthy; a cold first render can exceed one request's timeout.
probe_settled() {
  local attempt
  for attempt in 1 2 3; do
    probe && return 0
    sleep 3
  done
  return 1
}

# Reload rather than recreate: Caddy keeps its connections and certificates.
reload_caddy() {
  compose exec -T caddy caddy reload --config /etc/caddy/Caddyfile
}

# apply starts what changed and waits until it is healthy. Compose recreates a
# service only when its image or its own configuration changed, and Caddy takes
# only DOMAIN from .env, so a release that rewrites the image references leaves
# Caddy running. Caddy reads its Caddyfile only when told to, so it is reloaded
# when the file differs from the one the last good release ran, or when the
# caller says it already reloaded a different one (a rollback must undo that).
apply() {
  local force_reload=${1:-}
  compose up -d --wait --wait-timeout "$wait_timeout" --remove-orphans || return 1
  if [ -n "$force_reload" ] || ! cmp -s Caddyfile "$applied/Caddyfile" 2>/dev/null; then
    reload_caddy || return 1
  fi
}

# prune_images removes the api and web images that are neither of this release
# nor of the one before it, so the disk holds the running version and the one to
# roll back to. They are matched by image ID because a digest-pinned pull leaves
# no tag. An image a container still uses is refused by docker and left in place.
prune_images() {
  local keep='' ref id repo
  for ref in "$new_api" "$new_web" "$previous_api" "$previous_web"; do
    keep="$keep $(docker image inspect --format '{{.Id}}' "$ref" 2>/dev/null || true)"
  done
  for repo in "$image_prefix/api" "$image_prefix/web"; do
    docker image ls --no-trunc --quiet "$repo" | sort -u | while read -r id; do
      case "$keep" in *"$id"*) continue ;; esac
      docker image rm "$id" >/dev/null 2>&1 || true
    done
  done
  docker image prune -f >/dev/null
}

# remove_failed deletes the images of a release that failed, so failures do not
# pile up. When they equal the previous release's there is nothing to remove.
remove_failed() {
  [ "$new_api" = "$previous_api" ] || docker image rm "$new_api" >/dev/null 2>&1 || true
  [ "$new_web" = "$previous_web" ] || docker image rm "$new_web" >/dev/null 2>&1 || true
}

# running_image prints the reference a service's container was created from, or
# nothing when it has no container.
running_image() {
  local id
  id=$(compose ps -q "$1" 2>/dev/null | head -n 1) || return 0
  [ -z "$id" ] || docker inspect --format '{{.Config.Image}}' "$id" 2>/dev/null || true
}

# The release to roll back to is the one in .env. The first run after the
# workflow stopped deploying inline has none there, and the running containers
# know what they were started from; the local :latest tag does not, because it
# stays on an older release once releases are pulled by digest.
previous_api=$(env_value PYPX_API_IMAGE)
previous_api=${previous_api:-$(running_image api)}
previous_api=${previous_api:-$image_prefix/api:latest}
previous_web=$(env_value PYPX_WEB_IMAGE)
previous_web=${previous_web:-$(running_image web)}
previous_web=${previous_web:-$image_prefix/web:latest}

# restore_config puts back the compose file and Caddyfile of the last good
# release. deploy.yml copies the new ones in before this script runs.
restore_config() {
  if [ -f "$applied/docker-compose.yml" ]; then
    cp "$applied/docker-compose.yml" docker-compose.yml
    cp "$applied/Caddyfile" Caddyfile
  fi
}

# The search index is pypx.db-search with its -wal and -shm files, beside the
# cache database. The copy lives in the volume, so no other disk is needed.
index_files='pypx.db-search pypx.db-search-wal pypx.db-search-shm'
index_copy=.search-rollback
# Only a release that changes the api image can change the index.
index_guarded=0
[ "$new_api" = "$previous_api" ] || index_guarded=1
index_saved=0

# volume_sh runs a script as root on the data volume from the api image, the way
# own-api-data.sh does, with the capabilities the file work needs.
volume_sh() { # script, then compose run options such as -e NAME=value
  local script=$1; shift
  compose run --rm --no-deps -T --user 0 \
    --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER \
    -e FILES="$index_files" -e COPY="$index_copy" "$@" \
    --entrypoint /bin/sh api -c "$script"
}

# The copy of the index and the converted index can both be on the volume while
# the api rebuilds, and the api reports itself unready below the free-space
# floor, so the room needed is twice the index plus the floor. The copy being
# replaced counts as free.
room_script='
cd /data
need=0
for f in $FILES; do
  if [ -f "$f" ]; then need=$((need + ($(wc -c < "$f") + 1023) / 1024)); fi
done
held=$(du -sk "$COPY" 2>/dev/null | cut -f1)
free=$(df -Pk /data | tail -n 1 | tr -s " " | cut -d" " -f4)
required=$((2 * need + FLOOR_MB * 1024))
echo "search index $((need / 1024)) MiB, free $(((free + ${held:-0}) / 1024)) MiB, needed $((required / 1024)) MiB"
[ $((free + ${held:-0})) -ge "$required" ] || exit 4
'
save_script='
set -e
cd /data
rm -rf "$COPY"
mkdir "$COPY"
for f in $FILES; do
  if [ -f "$f" ]; then
    cp -p "$f" "$COPY/$f"
    cmp "$f" "$COPY/$f"
  fi
done
sync
touch "$COPY/complete"
'
restore_script='
set -e
cd /data
[ -f "$COPY/complete" ] || exit 5
rm -f $FILES
for f in $FILES; do
  if [ -f "$COPY/$f" ]; then cp -p "$COPY/$f" "$f"; fi
done
sync
'
discard_script='rm -rf "/data/$COPY"'

# check_index_room fails the release before anything changes when the volume has
# no room for the copy.
check_index_room() {
  [ "$index_guarded" = 1 ] || return 0
  volume_sh "$room_script" -e FLOOR_MB="$index_floor_mb"
}

# save_index stops the api, so that its files are whole and no writer is left,
# and copies the index. A rollback puts the copy back.
save_index() {
  [ "$index_guarded" = 1 ] || return 0
  compose stop api || return 1
  volume_sh "$save_script" || return 1
  index_saved=1
  echo "Saved the search index in /data/$index_copy of the api_data volume"
}

# restore_index replaces the index with the copy, after stopping the api that may
# be running on the converted one. It needs the previous api image, which
# set_images has already put in the environment.
restore_index() {
  [ "$index_saved" = 1 ] || return 0
  compose stop api || return 1
  volume_sh "$restore_script" && echo "Put back the search index saved before this release" >&2
}

# discard_index removes the copy once the running release no longer needs it.
discard_index() {
  [ "$index_saved" = 1 ] || return 0
  volume_sh "$discard_script" ||
    echo "Could not remove /data/$index_copy from the api_data volume; remove it by hand" >&2
}

# rollback puts the previous release back and never returns: it exits non-zero,
# because the release did not pass. A step that stopped the api leaves it down
# until here.
rollback() {
  echo "Deployment of ${release} failed; restoring the previous images" >&2
  compose ps >&2 || true
  compose logs --tail=30 >&2 || true
  set_images "$previous_api" "$previous_web"
  restore_config
  if restore_index && apply force_reload && probe_settled; then
    discard_index
    remove_failed
    echo "Rolled back to api ${previous_api}, web ${previous_web}" >&2
  else
    echo "Rollback failed; manual intervention required" >&2
    [ "$index_saved" != 1 ] || echo "The search index before this release is in /data/$index_copy of the api_data volume" >&2
  fi
  exit 1
}

# Pull before changing anything: a missing image leaves production running as
# it was. This is the only pull, and it comes before any step that stops the
# API, so a registry that fails halfway cannot leave production down.
if ! PYPX_API_IMAGE=$new_api PYPX_WEB_IMAGE=$new_web compose pull api web; then
  restore_config
  echo "Could not pull the images of ${release}; nothing was changed" >&2
  exit 1
fi

if ! check_index_room; then
  restore_config
  echo "No room on the api_data volume to keep the search index for a rollback; nothing was changed" >&2
  exit 1
fi

# One-time: the API image runs as uid 10001, so a volume the old root API wrote
# must change owner before the new API starts. The step runs from the new image
# and stops the old API, which is why the release to roll back to was read above,
# and why a failure from here on rolls back. A marker in the volume makes it a
# no-op on later releases. Delete this block and deploy/own-api-data.sh once
# production has run it.
if [ -f own-api-data.sh ] && ! COMPOSE=$compose_command sh ./own-api-data.sh; then
  echo "Could not give api_data to the API's user" >&2
  rollback
fi

save_index || { echo "Could not save the search index" >&2; rollback; }

set_images "$new_api" "$new_web"
if apply && probe_settled; then
  mkdir -p "$applied"
  cp docker-compose.yml Caddyfile "$applied/"
  # The release already serves traffic, so a failed cleanup must not fail it.
  discard_index
  prune_images || echo "Could not remove old images; remove them by hand" >&2
  echo "Deployed ${release}: api ${new_api}, web ${new_web}"
  exit 0
fi

rollback

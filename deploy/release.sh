#!/usr/bin/env bash
# Deploys one release on the droplet and rolls back when it does not work.
# deploy.yml copies this next to docker-compose.yml and runs it from /opt/pypx
# with the digest-pinned images it resolved for the release:
#
#   PYPX_API_IMAGE=ghcr.io/…/api@sha256:… PYPX_WEB_IMAGE=ghcr.io/…/web@sha256:… \
#     bash release.sh v1.2.3
#
# The two references are kept in /opt/pypx/docker-compose.override.yml, which
# Compose loads after docker-compose.yml, so a later `docker compose up` keeps
# the release that passed whatever image the compose file itself names. The
# script exits 0 only when the new release serves traffic through Caddy. Any
# other exit means the release did not pass; the script has then put the previous
# images, compose file and Caddyfile back, and says "Rollback failed" when that
# did not work.
#
# Before it copies a release's compose file and Caddyfile in, deploy.yml runs
# `bash release.sh --keep-config`, which saves the ones now on the host as the
# config to roll back to when no release has passed yet.
#
# While the api image changes, the search index in the api_data volume is copied
# before the new api prepares it and put back by a rollback: a release can
# convert the index in place, and an older api on a converted index silently
# ignores every package it ingests. The copy needs free space on the volume,
# which is checked first; INDEX_FLOOR_MB sets how much space must remain. A
# complete copy left by an earlier release is never replaced, because after a
# failed rollback it is the only index the older api can use.
#
# The release's own bookkeeping, meaning the image references and the copies of
# the compose file and Caddyfile to record once it passes, is written before
# anything changes and put in place with renames, which need no new disk space.
# A full disk therefore fails a release before it touches production, and the
# record of a release that passed cannot fail for want of room. The index copy
# and its restore still write data while the api is stopped; the room check
# above is what covers them. A rollback copies the last good compose file and
# Caddyfile back over the ones the workflow put in place. When it cannot put the
# image references back it keeps them in .applied/images.previous, and no release
# starts until they are put back, because the next one would take the references
# of the failed release for the previous release. When it cannot put the files
# back it neither restores the index nor recreates a service under the files it
# could not restore. It starts the containers it stopped by id only if database
# preparation did not already write to the index.
set -euo pipefail

# The release that last passed every check is a directory in $applied that holds
# its compose file, its Caddyfile and, once a release has passed, the image
# references it ran, named by the file $applied/current.
applied=.applied
images_file=docker-compose.override.yml

# applied_dir prints that directory, or fails when there is none. A directory is
# named only after both files were copied whole, so a copy that stopped half way
# is never taken for the last good config.
applied_dir() {
  local name
  name=$(cat "$applied/current" 2>/dev/null) || return 1
  [ -f "$applied/$name/docker-compose.yml" ] && [ -f "$applied/$name/Caddyfile" ] || return 1
  echo "$applied/$name"
}

# stage_config copies the compose file and Caddyfile now on the host, and the
# file of image references it is given, into a directory of their own and writes
# the pointer that will name it. Recording them is then one rename of the
# pointer, so the previous pair stays whole until the new one is, and the
# references of the release that passed are recorded with its files.
new_config=$applied/config.$$.$(date +%s)
stage_config() { # [file of the release's image references]
  mkdir -p "$new_config" &&
    cp docker-compose.yml Caddyfile "$new_config/" &&
    { [ -z "${1:-}" ] || cp "$1" "$new_config/$images_file"; } &&
    echo "${new_config##*/}" > "$applied/current.new"
}
record_config() {
  mv "$applied/current.new" "$applied/current"
}
# prune_config removes every config directory but the recorded one.
prune_config() {
  local dir
  for dir in "$applied"/config.*; do
    [ "$dir" = "$new_config" ] || rm -rf "$dir"
  done
}

# keep_config saves the compose file and Caddyfile now on the host as the config
# to return to. Until a release has passed there is no other copy, and the new
# Caddyfile would stay in front of the old web image, which sets no
# Content-Security-Policy of its own. Once a release has passed, or on a host
# that has no config yet, this does nothing.
keep_config() {
  applied_dir > /dev/null && return 0
  [ -f docker-compose.yml ] && [ -f Caddyfile ] || return 0
  stage_config && record_config && prune_config
}
if [ "${1:-}" = --keep-config ]; then keep_config; exit 0; fi

release=${1:?release name required}
new_api=${PYPX_API_IMAGE:?PYPX_API_IMAGE required}
new_web=${PYPX_WEB_IMAGE:?PYPX_WEB_IMAGE required}
# These are written unquoted into the override file, which is YAML.
case "$release$new_api$new_web" in
  *[!a-zA-Z0-9_.:/@-]*) echo 'Invalid release name or image reference' >&2; exit 1 ;;
esac

# Overridable so the script can be exercised against a local stack.
compose_command=${COMPOSE_COMMAND:-docker compose}
probe_host=${PROBE_HOST:-pypx.app}
probe_port=${PROBE_PORT:-443}
probe_local_ca=${PROBE_LOCAL_CA:-}
image_prefix=${IMAGE_PREFIX:-ghcr.io/mattstrayer/pypx}
wait_timeout=${WAIT_TIMEOUT:-180}
index_floor_mb=${INDEX_FLOOR_MB:-50} # the API reports itself unready below this much free space

compose() { $compose_command "$@"; }

# images_yml prints the override that pins the two services to these images.
images_yml() {
  printf '# Written by release.sh: the images of the release that passed.\nservices:\n  api:\n    image: %s\n  web:\n    image: %s\n' "$1" "$2"
}

# image_of prints the image the override pins a service to, or nothing.
image_of() {
  [ -f "$images_file" ] || return 0
  awk -v svc="$1" '/^  [a-z]+:$/ { cur = $1; sub(/:$/, "", cur) } /^    image: / && cur == svc { print $2 }' "$images_file"
}

# stage writes everything the release will put in place, before anything changes.
# A failure here has changed nothing.
stage() {
  mkdir -p "$applied" &&
    images_yml "$new_api" "$new_web" > "$applied/images.new" &&
    images_yml "$previous_api" "$previous_web" > "$applied/images.previous" &&
    stage_config "$applied/images.new"
}

# clear_staged removes what a release that did not pass staged. It must not run
# while images.previous is the only record of the references to put back.
clear_staged() {
  rm -rf "$new_config" "$applied"/images.new "$applied"/images.previous "$applied"/current.new 2>/dev/null || true
}

images_committed=0
commit_images() {
  mv "$applied/images.new" "$images_file" && images_committed=1
}
restore_images() {
  [ "$images_committed" = 0 ] && return 0
  mv "$applied/images.previous" "$images_file" && images_committed=0
}

# Probe uncached routes through Cloudflare: only the edge holds the zone's
# client key. In the isolated release harness, trust the stand-in Caddy CA
# instead and stay on loopback. An empty search index must fail either probe.
probe() {
  local path url body status tls_args=()
  if [ -n "$probe_local_ca" ]; then
    tls_args=(--resolve "${probe_host}:${probe_port}:127.0.0.1" --cacert "$probe_local_ca")
  fi
  for path in / /api/health '/api/search?q=requests'; do
    url="https://${probe_host}:${probe_port}${path}"
    body=$(curl --fail --silent --show-error --max-time 15 --write-out '\n%{http_code}' \
      ${tls_args[@]+"${tls_args[@]}"} "$url") || return 1
    status=${body##*$'\n'}
    if [ "$status" != 200 ]; then
      echo "Expected HTTP 200 at $path, got $status" >&2
      return 1
    fi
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
  local force_reload=${1:-} last
  compose up -d --wait --wait-timeout "$wait_timeout" --remove-orphans || return 1
  if [ -n "$force_reload" ] || ! { last=$(applied_dir) && cmp -s Caddyfile "$last/Caddyfile"; }; then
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

# The release to roll back to is the one in the override file. The first run
# after the workflow stopped deploying inline has none there, and the running
# containers know what they were started from; the local :latest tag does not,
# because it stays on an older release once releases are pulled by digest.
previous_api=$(image_of api)
previous_api=${previous_api:-$(running_image api)}
previous_api=${previous_api:-$image_prefix/api:latest}
previous_web=$(image_of web)
previous_web=${previous_web:-$(running_image web)}
previous_web=${previous_web:-$image_prefix/web:latest}

# The containers that run now, by id. A rollback that cannot restore the compose
# file starts the ones it stopped by id, because Compose would read the file it
# could not restore.
running_containers=$(compose ps -q api web 2>/dev/null | tr '\n' ' ') || running_containers=

# restore_config puts back the compose file and Caddyfile of the last good
# release. deploy.yml copies the new ones in before this script runs. It copies
# over the files, so the Caddy container's mount of the Caddyfile keeps seeing it.
restore_config() {
  local dir
  dir=$(applied_dir) || return 0
  cp "$dir/docker-compose.yml" docker-compose.yml && cp "$dir/Caddyfile" Caddyfile
}

# The search index is pypx.db-search with its -wal and -shm files, beside the
# cache database. The copy lives in the volume, so no other disk is needed.
index_files='pypx.db-search pypx.db-search-wal pypx.db-search-shm'
index_copy=.search-rollback
# Only a release that changes the api image can change the index.
index_guarded=0
[ "$new_api" = "$previous_api" ] || index_guarded=1
index_saved=0
preparation_started=0

# volume_sh runs a script as root on the data volume from the api image, with
# the capabilities the file work needs.
volume_sh() { # script, then compose run options such as -e NAME=value
  local script=$1; shift
  compose run --rm --no-deps -T --user 0 \
    --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER \
    -e FILES="$index_files" -e COPY="$index_copy" "$@" \
    --entrypoint /bin/sh api -c "$script"
}

# A complete copy is the index of a release whose rollback did not finish, or
# one that could not be removed: replacing it could destroy the only index the
# older api can use, so the release stops before anything changes (exit 6). That
# holds for every release, also one that keeps the api image: after a rollback
# that could not finish, the api image in the override file is the older one, and
# starting it would put it on the converted index. The copy of the index and the
# converted index can both be on the volume while the api rebuilds, and the api
# reports itself unready below the free-space floor, so a release that changes
# the api image needs twice the index plus the floor. An unfinished copy counts
# as free.
room_script='
cd /data
[ ! -e "$COPY/complete" ] || exit 6
[ "$GUARDED" = 1 ] || exit 0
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

# check_index_room fails the release before anything stops when the volume has
# no room for the copy or still holds the copy of an earlier release.
check_index_room() {
  volume_sh "$room_script" -e FLOOR_MB="$index_floor_mb" -e GUARDED="$index_guarded"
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

# run_prepare runs `/pypx-api prepare-databases` with the given arguments from
# the new api image, as the API user with the service's volume and limits. Bound
# the one-off container from inside: timing out the Compose client alone could
# leave a SQLite writer running while rollback puts the saved index back.
# BusyBox timeout needs a waiting parent shell to enforce its deadline; it fails
# as PID 1.
run_prepare() { # [phase]
  compose run --rm --no-deps -T --entrypoint /bin/sh api \
    -c '/bin/busybox timeout -s KILL 600 /pypx-api prepare-databases "$@"; exit "$?"' prepare "$@"
}

# The image's io.pypx.prepare-databases label says how it prepares: 1 is one
# command that does all of it, the search index conversion included, so it runs
# after the api stopped; 2 splits it. Its cache phase runs while the previous api
# serves, because its migrations only add and leave the index alone: a migration
# that reads every row then slows the previous api's cache writes instead of
# keeping the site down. Its search phase runs after the api stopped.
prepare_cache() {
  [ "$prepare_supported" = 2 ] || return 0
  run_prepare cache
}
prepare_databases() {
  case $prepare_supported in
    1) preparation_started=1; run_prepare ;;
    2) preparation_started=1; run_prepare search ;;
  esac
}

# restore_index replaces the index with the copy, after stopping the api that may
# be running on the converted one. It runs from the previous api image, which
# restore_images has already put in the override file.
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

# fail_unchanged ends a release that failed before anything stopped: it puts back
# what the workflow and this script replaced and leaves the running release as it
# was.
fail_unchanged() { # message
  local whole=1
  restore_images || whole=0
  restore_config || whole=0
  if [ "$whole" = 1 ]; then
    clear_staged
    echo "$1; nothing was changed" >&2
  else
    echo "$1; could not put back every file of the previous release" >&2
    [ "$images_committed" = 0 ] || echo "The image references of the previous release are in $applied/images.previous; ${images_file} names those of ${release}" >&2
  fi
  exit 1
}

# rollback puts the previous release back and never returns: it exits non-zero,
# because the release did not pass. A step that stopped the api leaves it down
# until here. Every step is allowed to fail. The index is restored and services
# are recreated only under the files and image references of the previous
# release. When they cannot all be put back, the containers that were stopped
# can only be started by id if preparation has not touched the index.
rollback() {
  local whole=1 config_back=1 images_back=1
  echo "Deployment of ${release} failed; restoring the previous images" >&2
  compose ps >&2 || true
  compose logs --tail=30 >&2 || true
  restore_config || config_back=0
  restore_images || images_back=0
  if [ "$config_back" = 1 ] && [ "$images_back" = 1 ]; then
    restore_index && apply force_reload && probe_settled || whole=0
  else
    whole=0
    if [ "$preparation_started" = 0 ] && [ -n "$running_containers" ]; then
      docker start $running_containers >&2 || true
    fi
  fi
  if [ "$whole" = 1 ]; then
    discard_index
    remove_failed
    clear_staged
    echo "Rolled back to api ${previous_api}, web ${previous_web}" >&2
  else
    echo "Rollback failed; manual intervention required" >&2
    [ "$config_back" = 1 ] || echo "The compose file and Caddyfile on the host may not be those of the previous release; its copies are in $(applied_dir || echo "$applied")" >&2
    [ "$images_committed" = 0 ] || echo "The image references of the previous release are in $applied/images.previous; ${images_file} still names those of ${release}" >&2
    [ "$index_saved" != 1 ] || echo "The search index before this release is in /data/$index_copy of the api_data volume" >&2
  fi
  exit 1
}

# A rollback that could not put the image references back leaves them in
# images.previous while the override file names those of the release that failed.
# Staging another release now would overwrite that record, and the release it
# takes for the previous one is the failed one. When the override names the
# references recorded with the last release that passed, images.previous is what
# the cleanup after that release left behind, and the release is healthy.
if [ -f "$images_file" ] && [ -f "$applied/images.previous" ] && ! cmp -s "$applied/images.previous" "$images_file"; then
  if last=$(applied_dir) && cmp -s "$last/$images_file" "$images_file"; then
    rm -f "$applied/images.previous" || fail_unchanged "Could not remove $applied/images.previous"
  else
    restore_config
    echo "An earlier release did not finish rolling back: $applied/images.previous holds the image references to put back and $images_file names others; nothing was changed" >&2
    exit 1
  fi
fi

stage || fail_unchanged "Could not write the files of ${release}"

# Pull before changing anything: a missing image leaves production running as
# it was. This is the only pull, it names the images itself so that the compose
# file cannot substitute others, and it comes before any step that stops the
# API, so a registry that fails halfway cannot leave production down.
{ docker pull "$new_api" && docker pull "$new_web"; } >&2 ||
  fail_unchanged "Could not pull the images of ${release}"

# Older images do not have the preparation command. In particular, a manual
# rollback to a historical tag must not invoke its server as a one-off writer.
prepare_supported=
if [ "$index_guarded" = 1 ]; then
  prepare_supported=$(docker image inspect --format '{{ index .Config.Labels "io.pypx.prepare-databases" }}' "$new_api") ||
    fail_unchanged "Could not inspect the API image of ${release}"
fi

# From here every compose command runs the release's images, whatever the
# compose file names.
commit_images || fail_unchanged "Could not put the images of ${release} in place"

room=0
check_index_room || room=$?
case $room in
  0) ;;
  4) fail_unchanged "No room on the api_data volume to keep the search index for a rollback" ;;
  6) fail_unchanged "The search index of an earlier release is still in /data/${index_copy} of the api_data volume; put it back or remove it first" ;;
  *) fail_unchanged "Could not check the api_data volume for the search index copy" ;;
esac

prepare_cache || fail_unchanged "Could not prepare the cache database of ${release}"
save_index || { echo "Could not save the search index" >&2; rollback; }
prepare_databases || { echo "Could not prepare the API databases" >&2; rollback; }

if apply && probe_settled; then
  record_config || { echo "Could not record ${release} as the release that passed" >&2; rollback; }
  # From here the release is recorded: none of this may fail it, and a cleanup
  # that does not finish is taken up by the guard above.
  rm -f "$applied/images.previous" || echo "Could not remove $applied/images.previous; the next release removes it" >&2
  prune_config || echo "Could not remove the config copies of earlier releases from $applied; remove them by hand" >&2
  # The release already serves traffic, so a failed cleanup must not fail it.
  discard_index
  prune_images || echo "Could not remove old images; remove them by hand" >&2
  echo "Deployed ${release}: api ${new_api}, web ${new_web}"
  exit 0
fi

rollback

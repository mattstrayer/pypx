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
set -euo pipefail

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

applied=.applied # copy of the config that last passed every check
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

# Pull before changing anything: a missing image leaves production running as
# it was.
if ! PYPX_API_IMAGE=$new_api PYPX_WEB_IMAGE=$new_web compose pull api web; then
  restore_config
  echo "Could not pull the images of ${release}; nothing was changed" >&2
  exit 1
fi

set_images "$new_api" "$new_web"
if apply && probe_settled; then
  mkdir -p "$applied"
  cp docker-compose.yml Caddyfile "$applied/"
  # The release already serves traffic, so a failed cleanup must not fail it.
  prune_images || echo "Could not remove old images; remove them by hand" >&2
  echo "Deployed ${release}: api ${new_api}, web ${new_web}"
  exit 0
fi

echo "Deployment of ${release} failed; restoring the previous images" >&2
compose ps >&2 || true
compose logs --tail=30 >&2 || true
set_images "$previous_api" "$previous_web"
restore_config
if apply force_reload && probe_settled; then
  remove_failed
  echo "Rolled back to api ${previous_api}, web ${previous_web}" >&2
else
  echo "Rollback failed; manual intervention required" >&2
fi
exit 1

#!/bin/sh
# One-time deploy step: give the existing api_data volume to uid 10001, the user
# the API image runs as. Run it from the directory holding docker-compose.yml,
# after `docker compose pull` and before the API is recreated. The marker file
# makes every later run a no-op, so the deploy can call it unconditionally.
set -eu

MARKER=/data/.owned-by-10001
# Callers without the compose plugin (docker-compose v1 or a standalone binary) set COMPOSE.
COMPOSE=${COMPOSE:-docker compose}

# The one-off container starts from the service definition, which drops every
# capability, so it adds back exactly what chown and touch need as root.
as_root() {
  $COMPOSE run --rm --no-deps -T --user 0 \
    --cap-add CHOWN --cap-add DAC_OVERRIDE \
    --entrypoint /bin/sh api -c "$1"
}

# Only exit code 1 means "marker absent". Any other failure (an image that will
# not start, for example) must stop here instead of stopping the API below.
status=0
as_root "test -e $MARKER" || status=$?
case "$status" in
  0) echo "api_data already belongs to uid 10001"; exit 0 ;;
  1) ;;
  *) echo "could not read api_data (exit $status)" >&2; exit "$status" ;;
esac

# The old API runs as root and could create a root-owned file after the chown
# below has passed it, so stop it first. The deploy recreates it right after.
$COMPOSE stop api
as_root "chown -R 10001:10001 /data && touch $MARKER && chown 10001:10001 $MARKER"
echo "api_data now belongs to uid 10001"

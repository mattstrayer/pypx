#!/bin/sh
# One-time deploy step: give the existing api_data volume to uid 10001, the user
# the API image runs as. Run it from the directory holding docker-compose.yml,
# after `docker compose pull` and before the API is recreated. The marker file
# makes every later run a no-op, so the deploy can call it unconditionally.
set -eu

MARKER=/data/.owned-by-10001
# A host without the docker compose plugin sets COMPOSE to a standalone Compose v2
# binary; Compose v1 has no `run --cap-add`, so it cannot run this script.
COMPOSE=${COMPOSE:-docker compose}

# The one-off container starts from the service definition, which drops every
# capability, so it adds back exactly what chown and touch need as root.
as_root() {
  $COMPOSE run --rm --no-deps -T --user 0 \
    --cap-add CHOWN --cap-add DAC_OVERRIDE \
    --entrypoint /bin/sh api -c "$1"
}

# The one-off container exits 3 when the marker is missing. Compose itself exits 1
# when it cannot create or start that container (an image that will not start,
# for example), so 1 cannot mean "absent": acting on it would stop the API below
# with nothing able to chown. Every code but 0 and 3 stops the script here.
status=0
as_root "test -e $MARKER || exit 3" || status=$?
case "$status" in
  0) echo "api_data already belongs to uid 10001"; exit 0 ;;
  3) ;;
  *) echo "could not read api_data (exit $status)" >&2; exit "$status" ;;
esac

# The old API runs as root and could create a root-owned file after the chown
# below has passed it, so stop it first. The deploy recreates it right after.
$COMPOSE stop api
if ! as_root "chown -R 10001:10001 /data && touch $MARKER && chown 10001:10001 $MARKER"; then
  # The old API runs as root, so it still serves a volume that is partly chowned.
  echo "could not give api_data to uid 10001; starting the old API again" >&2
  $COMPOSE start api || echo "could not start the old API again" >&2
  exit 1
fi
echo "api_data now belongs to uid 10001"

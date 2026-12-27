#!/usr/bin/env bash
# check-caddy-csp.sh — run the repo Caddyfile in front of a stand-in API and web
# server and verify the Content-Security-Policy a browser receives.
#
# The web server sets each page's policy with a per-response script nonce
# (web/server/plugins/content-security-policy.ts). A browser enforces every
# policy it gets, so a second one from Caddy on that route would decide what
# runs, and a policy allowing 'unsafe-inline' scripts would make the nonce
# pointless. The claims under test:
#   1. Routes sent to the API (/api, /api/*, /llms.txt) get exactly one policy,
#      Caddy's, whose script sources exclude 'unsafe-inline' and which still
#      lets buildhop.io frame the site.
#   2. Every other route gets exactly the policy the web server sent, unchanged.
# Needs only Docker and the Caddy image pinned in deploy/docker-compose.prod.yml.
# Files are copied into containers rather than bind-mounted, so it also runs on
# Docker hosts that share few host paths.
set -euo pipefail

cd "$(dirname "$0")/.."

IMG=$(awk '/image: caddy:/ {print $2; exit}' deploy/docker-compose.prod.yml)
[ -n "$IMG" ] || { echo "no caddy image in deploy/docker-compose.prod.yml" >&2; exit 2; }

RUN="pypx-cspcheck-$$"
NET="$RUN-net"
WORK=$(mktemp -d)
cleanup() {
  docker rm -f "$RUN-upstream" "$RUN-subject" "$RUN-client" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

docker network create "$NET" >/dev/null

# start <name> <Caddyfile> [docker create args...]
start() {
  local name=$1 file=$2
  shift 2
  docker create --name "$name" --network "$NET" "$@" "$IMG" >/dev/null
  docker cp "$file" "$name:/etc/caddy/Caddyfile"
  docker start "$name" >/dev/null
}

WEB_POLICY="default-src 'self'; script-src 'self' 'nonce-c3RhbmQtaW4='"

# The stand-in API sets no policy, as the Go API sets none; the stand-in web
# server sets one, as the Nitro server does on every page.
cat >"$WORK/upstream.Caddyfile" <<EOF
{
	auto_https off
}
:8080 {
	respond "api"
}
:3000 {
	header Content-Security-Policy "$WEB_POLICY"
	respond "web"
}
EOF
start "$RUN-upstream" "$WORK/upstream.Caddyfile" --network-alias api --network-alias web
start "$RUN-subject" Caddyfile --network-alias subject -e DOMAIN=subject

docker run -d --name "$RUN-client" --network "$NET" "$IMG" sleep 600 >/dev/null

# policies <path> prints each Content-Security-Policy value of the response, one
# per line. BusyBox wget -S writes the response headers to stderr.
policies() {
  docker exec "$RUN-client" wget -S -O /dev/null --no-check-certificate -T 5 "https://subject$1" 2>&1 \
    | sed -nE 's/^[[:space:]]*[Cc]ontent-[Ss]ecurity-[Pp]olicy:[[:space:]]*//p' \
    | tr -d '\r'
}

for _ in $(seq 1 30); do
  if docker exec "$RUN-client" wget -qO /dev/null --no-check-certificate -T 5 https://subject/api/health 2>/dev/null; then
    ready=1
    break
  fi
  sleep 1
done
[ "${ready:-}" = 1 ] || { echo "subject never answered" >&2; docker logs "$RUN-subject" 2>&1 | tail -20 >&2; exit 2; }

fail=0
ok() { echo "OK    $1"; }
bad() { echo "FAIL  $1"; fail=1; }

# directive <policy> <name> prints the directive's sources, empty when absent.
directive() {
  printf '%s' "$1" | tr ';' '\n' | sed -nE "s/^[[:space:]]*$2[[:space:]]+//p" | head -1
}

# 1. Routes Caddy sends to the API.
for path in /api /api/health /llms.txt; do
  got=$(policies "$path")
  count=$(printf '%s' "$got" | grep -c . || true)
  if [ "$count" != 1 ]; then
    bad "$path: want exactly one policy, got $count: $got"
    continue
  fi
  # A policy without script-src governs scripts through default-src.
  scripts=$(directive "$got" script-src)
  [ -n "$scripts" ] || scripts=$(directive "$got" default-src)
  if [ -z "$scripts" ]; then
    bad "$path: policy sets neither script-src nor default-src: $got"
  elif grep -qi "'unsafe-inline'" <<<"$scripts"; then
    bad "$path: script sources allow 'unsafe-inline': $scripts"
  else
    ok "$path: script sources exclude 'unsafe-inline': $scripts"
  fi
  frames=$(directive "$got" frame-ancestors)
  if grep -qw 'https://buildhop.io' <<<"$frames" && grep -qw 'https://www.buildhop.io' <<<"$frames"; then
    ok "$path: frame-ancestors allows buildhop.io"
  else
    bad "$path: frame-ancestors does not allow buildhop.io: '$frames'"
  fi
done

# 2. Routes Caddy sends to the web server.
for path in / /packages/six; do
  got=$(policies "$path")
  if [ "$got" = "$WEB_POLICY" ]; then
    ok "$path: only the web server's policy, unchanged"
  else
    bad "$path: want only the web server's policy '$WEB_POLICY', got: $got"
  fi
done

exit "$fail"

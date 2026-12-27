#!/usr/bin/env bash
# check-caddy-client-ip.sh — run the repo Caddyfile in front of an echo upstream
# and verify which client address the API would see.
#
# The API rate-limits on X-Real-IP (api/internal/middleware/ratelimit.go), so
# the claim under test is: only Caddy sets it, and it equals CF-Connecting-IP
# only when the TCP peer is inside trusted_proxies.
#   1. Peer outside Cloudflare's ranges (the Caddyfile as shipped): a forged
#      CF-Connecting-IP, X-Real-IP and X-Forwarded-For are all ignored on every
#      proxied route; the upstream sees the peer's own address and no
#      CF-Connecting-IP.
#   2. Peer inside trusted_proxies (the same Caddyfile with the trusted range
#      swapped for the test network, the one change made): the upstream sees the
#      CF-Connecting-IP value, and a forged X-Real-IP still never survives.
# Needs only Docker and the Caddy image pinned in deploy/docker-compose.prod.yml.
# Files are copied into containers rather than bind-mounted, so it also runs on
# Docker hosts that share few host paths.
set -euo pipefail

cd "$(dirname "$0")/.."

IMG=$(awk '/image: caddy:/ {print $2; exit}' deploy/docker-compose.prod.yml)
[ -n "$IMG" ] || { echo "no caddy image in deploy/docker-compose.prod.yml" >&2; exit 2; }

RUN="pypx-ipcheck-$$"
NET="$RUN-net"
WORK=$(mktemp -d)
cleanup() {
  docker rm -f "$RUN-upstream" "$RUN-subject" "$RUN-trusted" "$RUN-client" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

docker network create "$NET" >/dev/null
SUBNET=$(docker network inspect "$NET" --format '{{(index .IPAM.Config 0).Subnet}}')

# start <name> <Caddyfile> [docker create args...]
start() {
  local name=$1 file=$2
  shift 2
  docker create --name "$name" --network "$NET" "$@" "$IMG" >/dev/null
  docker cp "$file" "$name:/etc/caddy/Caddyfile"
  docker start "$name" >/dev/null
}

# The upstream answers "<X-Real-IP>|<CF-Connecting-IP>|<X-Forwarded-For>".
cat >"$WORK/upstream.Caddyfile" <<'EOF'
{
	auto_https off
}
:8080, :3000 {
	respond "{http.request.header.X-Real-IP}|{http.request.header.CF-Connecting-IP}|{http.request.header.X-Forwarded-For}"
}
EOF
start "$RUN-upstream" "$WORK/upstream.Caddyfile" --network-alias api --network-alias web

start "$RUN-subject" Caddyfile --network-alias subject -e DOMAIN=subject

trusted_line=$(grep -cE '^[[:space:]]+trusted_proxies static ' Caddyfile)
[ "$trusted_line" = 1 ] || { echo "expected one trusted_proxies static line in Caddyfile, found $trusted_line" >&2; exit 2; }
sed -E "s#^([[:space:]]+trusted_proxies static ).*#\1$SUBNET#" Caddyfile >"$WORK/trusted.Caddyfile"
grep -q "trusted_proxies static $SUBNET\$" "$WORK/trusted.Caddyfile" || { echo "could not narrow trusted_proxies" >&2; exit 2; }
start "$RUN-trusted" "$WORK/trusted.Caddyfile" --network-alias trusted -e DOMAIN=trusted

docker run -d --name "$RUN-client" --network "$NET" "$IMG" sleep 600 >/dev/null
CLIENT_IP=$(docker inspect "$RUN-client" --format "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}")

# fetch <host> <path> [header...] prints the upstream's answer.
fetch() {
  local host=$1 path=$2 args=()
  shift 2
  for h in "$@"; do args+=(--header "$h"); done
  docker exec "$RUN-client" wget -qO- --no-check-certificate -T 5 ${args[@]+"${args[@]}"} "https://$host$path"
}

wait_ready() {
  for _ in $(seq 1 30); do
    if fetch "$1" /api/health >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "$1 never answered" >&2
  docker logs "$RUN-$1" 2>&1 | tail -20 >&2
  exit 2
}
wait_ready subject
wait_ready trusted

fail=0
expect() { # <label> <want> <got>
  if [ "$2" = "$3" ]; then
    echo "OK    $1: $3"
  else
    echo "FAIL  $1: want '$2', got '$3'"
    fail=1
  fi
}
field() { printf '%s' "$1" | cut -d'|' -f"$2"; }

forged=(
  "CF-Connecting-IP: 203.0.113.9"
  "X-Real-IP: 198.51.100.9"
  "X-Forwarded-For: 192.0.2.1"
)

# 1. Peer outside trusted_proxies, on each route that proxies: /api and /api/*
# and /llms.txt go to the API, everything else to the web server.
for path in /api /api/health /llms.txt /; do
  out=$(fetch subject "$path" "${forged[@]}")
  expect "untrusted peer, forged headers, $path: X-Real-IP is the peer's address" "$CLIENT_IP" "$(field "$out" 1)"
  expect "untrusted peer, forged headers, $path: CF-Connecting-IP removed upstream" "" "$(field "$out" 2)"
done

# 2. Peer inside trusted_proxies.
out=$(fetch trusted /api/health "CF-Connecting-IP: 203.0.113.9" "X-Real-IP: 198.51.100.9")
expect "trusted peer: X-Real-IP is the CF-Connecting-IP value" "203.0.113.9" "$(field "$out" 1)"
expect "trusted peer: CF-Connecting-IP removed upstream" "" "$(field "$out" 2)"

out=$(fetch trusted /api/health "X-Real-IP: 198.51.100.9")
expect "trusted peer without CF-Connecting-IP: forged X-Real-IP dropped" "$CLIENT_IP" "$(field "$out" 1)"

exit "$fail"

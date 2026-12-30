#!/usr/bin/env bash
# Exercises deploy/origin-pulls.sh against deploy/docker-compose.prod.yml and the
# real Caddyfile on this machine. Stand-ins answer for the api and web services,
# and a curl that presents a throwaway zone client certificate stands in for
# Cloudflare's edge. It checks the switch that "Require the zone's client
# certificate" in docs/cloudflare-setup.md describes:
#
#   - required mode with the zone's CA passes, keeps it in .env, lets the zone
#     certificate through and fails TLS without a certificate or with another
#     CA's
#   - required mode with a CA that did not issue the edge's certificate fails
#     its checks and puts off mode back, so the site answers again
#   - required mode that Caddy does not enforce fails the loopback check and
#     puts off mode back
#   - a CA file Caddy rejects, or one holding no certificate, changes nothing:
#     the CA in place stays and the live Caddy keeps running
#   - off mode lets a connection without a certificate through again
#
# Needs docker, plus docker compose or docker-compose, curl, openssl and
# python3, and pulls the Caddy image the compose file pins when it is not
# present. Takes about two minutes.
#
#   bash deploy/test-origin-pulls.sh          run the checks
#   bash deploy/test-origin-pulls.sh cleanup  remove what a failed run left behind
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
# The folder is bind-mounted into containers, so it must lie where the Docker
# daemon can share it; some desktop runtimes share only parts of the home folder.
work=${HARNESS_DIR:-$HOME/.cache/pypx-origin-pulls-test}
project=pypxoriginpullstest

# A client config of its own keeps the run away from the credential helpers
# behind the user's registry logins; the one image it pulls is public.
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

compose_files=docker-compose.yml:docker-compose.test.yml
cleanup() {
  if [ -d "$work/stack" ]; then
    (cd "$work/stack" && COMPOSE_PROJECT_NAME=$project COMPOSE_FILE=$compose_files \
      $engine down --volumes --remove-orphans >/dev/null 2>&1) || true
  fi
  rm -rf "$work" "$DOCKER_CONFIG"
}
if [ "${1:-}" = cleanup ]; then cleanup; exit 0; fi

trap cleanup EXIT
rm -rf "$work"
mkdir -p "$work/stack" "$work/certs"
stack=$work/stack
certs=$work/certs
log=$work/origin-pulls.log
last=$work/last.log
failures=0

pass() { echo "PASS  $1"; }
# STOP_AT_FIRST_FAILURE=1 ends the run at the first failed check, which is all a
# run against a deliberately broken origin-pulls.sh needs to show it is caught.
fail() { echo "FAIL  $1" >&2; failures=$((failures + 1)); [ "${STOP_AT_FIRST_FAILURE:-}" != 1 ] || exit 1; }
expect() { # description actual expected
  if [ "$2" = "$3" ]; then pass "$1 ($2)"; else fail "$1: got '$2', want '$3'"; fi
}
expect_tls_failure() { # description actual
  case "$2" in
    tls-7 | tls-28) fail "$1: nothing answered ($2)" ;;
    tls-*) pass "$1 ($2)" ;;
    *) fail "$1: got HTTP $2, want a TLS failure" ;;
  esac
}

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }
http_port=$(free_port)
https_port=$(free_port)

# ---- throwaway CAs and client certificates, as docs/cloudflare-setup.md makes
# them: zone is the one uploaded to the zone, other belongs to someone else ----
cat > "$certs/client.ext" <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=clientAuth
EOF
for client in zone other; do
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=$client-test-CA" \
    -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -keyout "$certs/$client-ca.key" -out "$certs/$client-ca.pem" 2>/dev/null
  openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$client-test-client" \
    -keyout "$certs/$client.key" -out "$certs/$client.csr" 2>/dev/null
  openssl x509 -req -in "$certs/$client.csr" -CA "$certs/$client-ca.pem" -CAkey "$certs/$client-ca.key" \
    -CAcreateserial -days 1 -extfile "$certs/client.ext" -out "$certs/$client.pem" 2>/dev/null
done
# Passes the script's own PEM check, then fails Caddy's.
printf -- '-----BEGIN CERTIFICATE-----\nbm90IGEgY2VydGlmaWNhdGU=\n-----END CERTIFICATE-----\n' > "$certs/broken-ca.pem"
echo 'not a certificate' > "$certs/empty-ca.pem"

# ---- the production compose file, Caddyfile and script under test ----
cp "$repo/deploy/docker-compose.prod.yml" "$stack/docker-compose.yml"
cp "$repo/Caddyfile" "$stack/Caddyfile"
cp "$repo/deploy/origin-pulls.sh" "$stack/origin-pulls.sh"
# Production's .env holds the API tokens and no CADDY_ORIGIN_PULLS line until
# the first switch writes one.
cat > "$stack/.env" <<ENV
DOMAIN=pypx.app
GITHUB_TOKEN=stand-in
NUXT_APP_SECRET=$(openssl rand -hex 32)
ENV
chmod 600 "$stack/.env"
# Docker creates a missing bind-mount folder as root on Linux. The script runs
# as root on the droplet; here it runs as the user who owns the stack.
mkdir -p "$stack/origin-pulls"
caddy_image=$(sed -n 's/^ *image: \(caddy:.*\)$/\1/p' "$repo/deploy/docker-compose.prod.yml")
# Only host ports and the two app services change; Caddy keeps every other
# setting of the production file. The stand-ins answer every path with their
# name, and pass the production health checks, which run every two seconds here.
cat > "$stack/docker-compose.test.yml" <<YAML
services:
  caddy:
    ports: !override
      - "127.0.0.1:${http_port}:80"
      - "127.0.0.1:${https_port}:443"
  api:
    image: $caddy_image
    command: ["caddy", "respond", "--listen", ":8080", "api"]
    healthcheck: {interval: 2s, timeout: 3s, retries: 3, start_period: 1s}
  web:
    image: $caddy_image
    command: ["caddy", "respond", "--listen", ":3000", "web"]
    healthcheck: {interval: 2s, timeout: 3s, retries: 3, start_period: 1s}
YAML

export COMPOSE_PROJECT_NAME=$project COMPOSE_FILE=$compose_files
cd "$stack"
compose() { $engine "$@"; }
compose up -d --wait --wait-timeout 120 >> "$log" 2>&1 || { cat "$log" >&2; exit 2; }

caddy_id() { compose ps -q caddy; }
for _ in $(seq 1 30); do
  docker cp "$(caddy_id):/data/caddy/pki/authorities/local/root.crt" "$certs/caddy-ca.pem" >/dev/null 2>&1 && break
  sleep 1
done
[ -s "$certs/caddy-ca.pem" ] || { echo "Caddy made no internal CA" >&2; exit 2; }

# fetch prints the HTTP status a client gets, or tls-<curl exit> when the
# connection ended before an HTTP answer. The client is zone, other or none.
fetch() { # client path
  local args=() rc=0 status
  [ "$1" = none ] || args=(--cert "$certs/$1.pem" --key "$certs/$1.key")
  status=$(curl --silent --output /dev/null --max-time 5 --write-out '%{http_code}' \
    --resolve "pypx.app:${https_port}:127.0.0.1" --cacert "$certs/caddy-ca.pem" \
    ${args[@]+"${args[@]}"} "https://pypx.app:${https_port}$2") || rc=$?
  if [ "$rc" = 0 ]; then echo "$status"; else echo "tls-$rc"; fi
}
env_mode() { sed -n 's/^CADDY_ORIGIN_PULLS=//p' .env | tr '\n' ' ' | sed 's/ $//'; }
file_mode() { python3 -c 'import os, stat, sys; print(oct(stat.S_IMODE(os.stat(sys.argv[1]).st_mode)))' "$1"; }

switch() { # arguments of origin-pulls.sh; output in $last and appended to $log, status returned
  local status=0
  COMPOSE_COMMAND=$engine PROBE_PORT=$https_port LOOPBACK_PORT=$https_port \
    PROBE_LOCAL_CA=$certs/caddy-ca.pem PROBE_CLIENT_CERT=$certs/zone.pem PROBE_CLIENT_KEY=$certs/zone.key \
    bash origin-pulls.sh "$@" > "$last" 2>&1 || status=$?
  { echo "=== origin-pulls.sh $*"; cat "$last"; } >> "$log"
  return $status
}
said() { grep -qF "$1" "$last"; } # words the last switch printed
stage() { cp "$certs/$1-ca.pem" zone-ca.pem.new; } # which CA the workflow copies in

# Compose reports Caddy started before it listens; the script under test waits
# the same way through its edge probe.
for _ in $(seq 1 30); do
  case "$(fetch none /api/health)" in tls-7) sleep 1 ;; *) break ;; esac
done

echo "--- before any switch: no mode in .env, Caddy accepts any client"
expect "no certificate reaches the API" "$(fetch none /api/health)" 200

echo "--- required with the zone's CA"
stage zone
status=0; switch required zone-ca.pem.new || status=$?
expect "the switch passes" "$status" 0
expect "the mode is kept in .env" "$(env_mode)" origin_pulls_required
expect "the other lines of .env stay" "$(grep -cE '^(DOMAIN=pypx.app|GITHUB_TOKEN=stand-in)$' .env)" 2
expect ".env keeps its permissions" "$(file_mode .env)" 0o600
expect "the CA is installed" "$(cmp -s origin-pulls/zone-ca.pem "$certs/zone-ca.pem" && echo same)" same
expect "the staged copy is removed" "$(test -e zone-ca.pem.new && echo left || echo removed)" removed
expect "the zone certificate reaches the web server" "$(fetch zone /)" 200
expect "the zone certificate reaches the API" "$(fetch zone /api/health)" 200
expect_tls_failure "no certificate fails TLS" "$(fetch none /api/health)"
expect_tls_failure "another CA's certificate fails TLS" "$(fetch other /api/health)"

echo "--- a CA file Caddy rejects changes nothing"
before=$(caddy_id)
cp "$certs/broken-ca.pem" zone-ca.pem.new
status=0; switch required zone-ca.pem.new || status=$?
expect "the switch fails" "$status" 1
expect "the CA in place stays" "$(cmp -s origin-pulls/zone-ca.pem "$certs/zone-ca.pem" && echo same)" same
expect "the live Caddy keeps running" "$(caddy_id)" "$before"
expect "the zone certificate still reaches the API" "$(fetch zone /api/health)" 200

echo "--- a CA file with no certificate changes nothing"
cp "$certs/empty-ca.pem" zone-ca.pem.new
status=0; switch required zone-ca.pem.new || status=$?
expect "the switch fails" "$status" 1
expect "the CA in place stays" "$(cmp -s origin-pulls/zone-ca.pem "$certs/zone-ca.pem" && echo same)" same
expect "the live Caddy keeps running" "$(caddy_id)" "$before"

echo "--- a CA folder the script cannot write changes nothing"
stage zone
chmod a-w origin-pulls
status=0; switch required zone-ca.pem.new || status=$?
chmod u+w origin-pulls
expect "the switch fails" "$status" 1
expect "the CA in place stays" "$(cmp -s origin-pulls/zone-ca.pem "$certs/zone-ca.pem" && echo same)" same
expect "the mode in .env stays" "$(env_mode)" origin_pulls_required
expect "the live Caddy keeps running" "$(caddy_id)" "$before"
if said 'The new CA could not be written'; then pass "the script names the write failure"; else
  fail "the script does not name the write failure"; fi

echo "--- required with a CA that did not issue the edge's certificate"
stage other
status=0; switch required zone-ca.pem.new || status=$?
expect "the switch fails" "$status" 1
expect "off mode is back in .env" "$(env_mode)" origin_pulls_off
expect "the edge's certificate reaches the API" "$(fetch zone /api/health)" 200
expect "no certificate reaches the API" "$(fetch none /api/health)" 200
if said 'Enforcement is off again and the edge answers'; then pass "the script says enforcement is off again"; else
  fail "the script does not say enforcement is off again"; fi

echo "--- required mode that Caddy does not enforce"
cp Caddyfile "$work/Caddyfile.orig"
sed 's/mode require_and_verify/mode verify_if_given/' "$work/Caddyfile.orig" > Caddyfile
stage zone
status=0; switch required zone-ca.pem.new || status=$?
expect "the switch fails" "$status" 1
expect "off mode is back in .env" "$(env_mode)" origin_pulls_off
if said 'On loopback (sni), a connection without a client certificate got HTTP 200'; then pass "the loopback check caught it"; else
  fail "the script does not name the loopback answer"; fi
cp "$work/Caddyfile.orig" Caddyfile

echo "--- required again, then off"
stage zone
status=0; switch required zone-ca.pem.new || status=$?
expect "the switch passes" "$status" 0
expect_tls_failure "no certificate fails TLS" "$(fetch none /api/health)"
status=0; switch off || status=$?
expect "switching off passes" "$status" 0
expect "the mode in .env" "$(env_mode)" origin_pulls_off
expect "no certificate reaches the API" "$(fetch none /api/health)" 200
expect "the zone certificate reaches the API" "$(fetch zone /api/health)" 200

if [ "$failures" != 0 ]; then
  echo "--- origin-pulls.sh output" >&2
  cat "$log" >&2
  echo "$failures check(s) failed" >&2
  exit 1
fi
echo "All checks passed"

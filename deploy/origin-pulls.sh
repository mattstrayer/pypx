#!/usr/bin/env bash
# Switches Caddy's zone-level Authenticated Origin Pulls check on the droplet and
# switches it back off when the site stops answering. origin-pulls.yml copies it
# to /opt/pypx and runs it there:
#
#   bash origin-pulls.sh required zone-ca.pem.new   install that CA, then require it
#   bash origin-pulls.sh off                        accept connections without it
#
# The mode lives in /opt/pypx/.env as CADDY_ORIGIN_PULLS, so the releases that
# follow keep it. Required mode is checked from both sides: through Cloudflare,
# / and /api/health must answer 200, which only the zone's client certificate
# lets through; on loopback, a connection without a certificate must fail TLS
# before any HTTP answer. When either check fails the script puts off mode back,
# recreates Caddy and exits non-zero. It never changes Cloudflare: enforcement
# goes off at the origin first, so the edge keeps reaching it.
set -euo pipefail

mode=${1:?usage: origin-pulls.sh required <CA file> | off}

# Overridable so the script can be exercised against a local stack, as
# release.sh is: there the edge is a curl that presents the zone's client
# certificate to a local Caddy whose internal CA it trusts.
compose_command=${COMPOSE_COMMAND:-docker compose}
probe_host=${PROBE_HOST:-pypx.app}
probe_port=${PROBE_PORT:-443}
probe_local_ca=${PROBE_LOCAL_CA:-}
probe_client_cert=${PROBE_CLIENT_CERT:-}
probe_client_key=${PROBE_CLIENT_KEY:-}
loopback_port=${LOOPBACK_PORT:-443}

ca=origin-pulls/zone-ca.pem
compose() { $compose_command "$@"; }

# set_mode writes CADDY_ORIGIN_PULLS into .env with one rename, keeping the
# file's other lines and its permissions: .env also holds the API tokens.
set_mode() {
  cp -p .env .env.origin-pulls &&
    awk -v line="CADDY_ORIGIN_PULLS=$1" '
      /^CADDY_ORIGIN_PULLS=/ { if (!done) print line; done = 1; next }
      { print }
      END { if (!done) print line }
    ' .env > .env.origin-pulls &&
    mv .env.origin-pulls .env
}

# A new container ends the TLS connections Cloudflare opened under the old mode
# or CA, which a reload would keep. The recreation is forced because Compose
# sees no change to Caddy when only the CA file is new, as on a CA rotation.
recreate_caddy() {
  compose up -d --no-deps --force-recreate --wait --wait-timeout 60 caddy
}

# edge_ok requests / and /api/health the way visitors do. Caddy has just been
# recreated, so the edge gets five tries, about a minute, before a failure
# counts; while required mode fails, so does the site.
edge_ok() {
  local path status attempt args=()
  if [ -n "$probe_local_ca" ]; then
    args=(--resolve "${probe_host}:${probe_port}:127.0.0.1" --cacert "$probe_local_ca")
  fi
  if [ -n "$probe_client_cert" ]; then
    args+=(--cert "$probe_client_cert" --key "$probe_client_key")
  fi
  for path in / /api/health; do
    for attempt in 1 2 3 4 5; do
      status=$(curl --silent --output /dev/null --max-time 10 --write-out '%{http_code}' \
        ${args[@]+"${args[@]}"} "https://${probe_host}:${probe_port}${path}") || true
      [ "$status" = 200 ] && break
      [ "$attempt" = 5 ] || sleep 3
    done
    if [ "$status" != 200 ]; then
      echo "Through the edge, $path answered $status instead of 200" >&2
      return 1
    fi
    echo "Through the edge, $path answered 200"
  done
}

# loopback_status prints the HTTP status a client without a certificate gets
# from Caddy on loopback, or the curl exit code as tls-<code> when no HTTP
# answer came. Loopback skips the cloud firewall, which an Internet-side probe
# would hit first. With sni, the client names the site as Cloudflare does;
# without it, it connects by address and names none.
loopback_status() { # sni | no-sni
  local status rc=0 url="https://127.0.0.1:${loopback_port}/api/health" args=()
  if [ "$1" = sni ]; then
    url="https://${probe_host}:${loopback_port}/api/health"
    args=(--resolve "${probe_host}:${loopback_port}:127.0.0.1")
  fi
  status=$(curl --silent --insecure --output /dev/null --max-time 10 --write-out '%{http_code}' \
    ${args[@]+"${args[@]}"} "$url") || rc=$?
  if [ "$rc" = 0 ]; then echo "$status"; else echo "tls-$rc"; fi
}

# A refused connection (7) or a timeout (28) means nothing answered, not that
# Caddy refused the handshake.
loopback_refused() {
  local result how
  for how in sni no-sni; do
    result=$(loopback_status "$how")
    case "$result" in
      tls-7 | tls-28)
        echo "On loopback ($how), Caddy did not answer (curl exit ${result#tls-})" >&2
        return 1 ;;
      tls-*)
        echo "On loopback ($how), a connection without a client certificate failed TLS (curl exit ${result#tls-})" ;;
      *)
        echo "On loopback ($how), a connection without a client certificate got HTTP $result" >&2
        return 1 ;;
    esac
  done
}

# install_ca keeps the CA in place as $ca.previous until Caddy accepts the new
# one. It is one && chain because set -e does not stop a function called as a
# condition, so a failed copy would otherwise go on to the validation.
install_ca() { # staged file
  mkdir -p origin-pulls &&
    rm -f "$ca.previous" &&
    { [ ! -f "$ca" ] || cp -p "$ca" "$ca.previous"; } &&
    cp "$1" "$ca.new" &&
    mv "$ca.new" "$ca"
}

switch_off() {
  set_mode origin_pulls_off && recreate_caddy && edge_ok
}

case "$mode" in
  required)
    staged=${2:?usage: origin-pulls.sh required <CA file>}
    grep -q -- '-----BEGIN CERTIFICATE-----' "$staged" || {
      echo "$staged holds no PEM certificate; nothing changed" >&2
      exit 1
    }
    install_ca "$staged" || {
      rm -f "$ca.new" || true
      echo "The new CA could not be written to $ca; enforcement was not changed" >&2
      exit 1
    }
    rm -f "$staged"
    # Caddy refuses required mode without a CA it can read, so check the new one
    # in a one-off container before the live container can stop on it. Until
    # Caddy is recreated, the live one keeps the CA it loaded. The one-off takes
    # the mode from this shell, which Compose prefers over .env.
    CADDY_ORIGIN_PULLS=origin_pulls_required compose run --rm --no-deps -T caddy \
      caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile || {
      if [ -f "$ca.previous" ]; then mv "$ca.previous" "$ca"; else rm -f "$ca"; fi
      echo "Caddy rejected required mode with the new CA; it was removed and enforcement was not changed" >&2
      exit 1
    }
    rm -f "$ca.previous"
    if set_mode origin_pulls_required && recreate_caddy && edge_ok && loopback_refused; then
      echo "Caddy requires the zone's client certificate"
      exit 0
    fi
    echo "Required mode failed its checks; switching enforcement back off" >&2
    if switch_off; then
      echo "Enforcement is off again and the edge answers; fix the client certificate before trying again" >&2
    else
      echo "Rollback failed: the edge does not answer with enforcement off either" >&2
    fi
    exit 1
    ;;
  off)
    switch_off || { echo "The edge does not answer with enforcement off" >&2; exit 1; }
    result=$(loopback_status sni)
    case "$result" in
      tls-*)
        echo "On loopback, a connection without a client certificate still failed (curl exit ${result#tls-})" >&2
        exit 1 ;;
    esac
    echo "On loopback, a connection without a client certificate got HTTP $result"
    echo "Caddy accepts connections without a client certificate"
    ;;
  *)
    echo "Unknown mode $mode: use required or off" >&2
    exit 1
    ;;
esac

#!/usr/bin/env bash
# Exercise the production Caddyfile and pinned image with disposable AOP keys.
set -euo pipefail
umask 077

ROOT=$(cd "$(dirname "$0")/.." && pwd)
WORK=$(mktemp -d "${TMPDIR:-/tmp}/pypx-origin-pulls.XXXXXX")
RUN=${ORIGIN_PULLS_TEST_NAME:-pypx-origin-pulls-$$}
ORIGIN=$RUN-caddy
IMG=$(awk '/image: caddy:/ {print $2; exit}' "$ROOT/deploy/docker-compose.prod.yml")
cd "$WORK"
cleanup() {
  docker rm -fv "$ORIGIN" "$RUN-upstream" >/dev/null 2>&1 || true
  docker network rm "$RUN" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

docker network create "$RUN" >/dev/null
cat >upstream.Caddyfile <<'EOF'
:8080 {
    respond "api"
}
:3000 {
    respond "web"
}
EOF
docker create --name "$RUN-upstream" --network "$RUN" --network-alias api --network-alias web "$IMG" >/dev/null
docker cp upstream.Caddyfile "$RUN-upstream:/etc/caddy/Caddyfile"
docker start "$RUN-upstream" >/dev/null

docker create --name "$ORIGIN" --network "$RUN" -p '127.0.0.1::80' -p '127.0.0.1::443' "$IMG" >/dev/null
docker cp "$ROOT/Caddyfile" "$ORIGIN:/etc/caddy/Caddyfile"
docker start "$ORIGIN" >/dev/null

check_origin() {
  local https http
  https=$(docker port "$ORIGIN" 443/tcp)
  http=$(docker port "$ORIGIN" 80/tcp)
  python3 - "${https##*:}" "${http##*:}" "$1" <<'PY'
import http.client
import ssl
import sys
import time

https_port, http_port = map(int, sys.argv[1:3])
mode = sys.argv[3]


def fetch(path, client=None):
    tls = ssl.create_default_context(cafile="server-ca.pem")
    if client:
        tls.load_cert_chain(f"{client}.pem", f"{client}.key")
    conn = http.client.HTTPSConnection("localhost", https_port, context=tls, timeout=3)
    try:
        conn.request("GET", path)
        response = conn.getresponse()
        return response.status, response.read()
    finally:
        conn.close()


client = "zone" if mode == "required" else None
for attempt in range(30):
    try:
        assert fetch("/api/health", client) == (200, b"api")
        break
    except (OSError, AssertionError):
        if attempt == 29:
            raise
        time.sleep(1)

if mode == "required":
    for path, upstream in [("/", b"web"), ("/api", b"api"), ("/api/health", b"api"), ("/llms.txt", b"api")]:
        assert fetch(path, "zone") == (200, upstream), path
        for rejected in [None, "other"]:
            try:
                result = fetch(path, rejected)
            except ssl.SSLCertVerificationError:
                raise
            except ssl.SSLError:
                continue
            raise AssertionError(f"{rejected or 'no certificate'} received {result} on {path}")
    print("Zone certificate reached web and API routes; missing and unrelated certificates failed TLS")
    conn = http.client.HTTPConnection("localhost", http_port, timeout=3)
    conn.request("GET", "/api/health")
    response = conn.getresponse()
    assert response.status == 308 and response.getheader("Location") == "https://localhost/api/health"
    conn.close()
    print("Plain HTTP only redirects to the authenticated listener")
else:
    print("With enforcement off, a client without a certificate reached the API")
PY
}

for _ in $(seq 1 30); do
  if docker cp "$ORIGIN:/data/caddy/pki/authorities/local/root.crt" server-ca.pem 2>/dev/null; then break; fi
  sleep 1
done
check_origin off

caddy() { docker exec -e "CADDY_ORIGIN_PULLS=$1" "$ORIGIN" caddy "${@:2}" --config /etc/caddy/Caddyfile --adapter caddyfile; }
if caddy origin_pulls_required validate >validate.log 2>&1; then
  echo 'Caddy accepted required mode without the zone CA' >&2
  exit 1
fi
grep -F 'zone-ca.pem: no such file or directory' validate.log

cat >client.ext <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=clientAuth
EOF
for client in zone other; do
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=$client-test-CA" \
    -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -keyout "$client-ca.key" -out "$client-ca.pem" 2>/dev/null
  openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$client-test-client" \
    -keyout "$client.key" -out "$client.csr" 2>/dev/null
  openssl x509 -req -in "$client.csr" -CA "$client-ca.pem" -CAkey "$client-ca.key" \
    -CAcreateserial -days 1 -extfile client.ext -out "$client.pem" 2>/dev/null
done
mkdir origin-pulls
cp zone-ca.pem origin-pulls/zone-ca.pem
docker cp origin-pulls "$ORIGIN:/etc/caddy/origin-pulls"
caddy origin_pulls_required reload
check_origin required

caddy origin_pulls_off reload
check_origin off

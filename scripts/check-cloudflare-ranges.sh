#!/usr/bin/env bash
# check-cloudflare-ranges.sh — compare the Caddyfile's trusted_proxies with the
# ranges Cloudflare publishes.
#
# The list decides two things: whose CF-Connecting-IP Caddy believes (so each
# visitor gets their own rate-limit bucket) and, copied into the DigitalOcean
# cloud firewall, who may reach ports 80 and 443. When Cloudflare adds a range
# and these lists do not, visitors routed through it share Caddy's address in
# one bucket or are blocked outright. The firewall is not readable from here;
# docs/cloudflare-setup.md says to update it with the Caddyfile.
# Exit 0 = same, 1 = differ, 2 = could not fetch the published lists.
set -u

cd "$(dirname "$0")/.."

v4=$(curl -fsS -m 20 --retry 3 https://www.cloudflare.com/ips-v4) || { echo "could not fetch ips-v4" >&2; exit 2; }
v6=$(curl -fsS -m 20 --retry 3 https://www.cloudflare.com/ips-v6) || { echo "could not fetch ips-v6" >&2; exit 2; }

# Each list ends without a newline, so join them explicitly.
published=$(printf '%s\n%s\n' "$v4" "$v6" | grep . | sort)
ours=$(grep -E '^[[:space:]]+trusted_proxies static ' Caddyfile | sed 's/.*static //' | tr ' ' '\n' | grep . | sort)

if diff <(printf '%s\n' "$published") <(printf '%s\n' "$ours"); then
  echo "OK  Caddyfile trusted_proxies matches Cloudflare's published ranges"
else
  echo "DIFFERENT  '<' is only published by Cloudflare, '>' is only in the Caddyfile; update Caddyfile and the DigitalOcean firewall together"
  exit 1
fi

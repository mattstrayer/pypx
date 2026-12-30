#!/bin/bash
# pypx — One-time droplet provisioning script
# Run as root on a fresh Ubuntu 24.04 droplet (1 vCPU, 1GB RAM)
set -euo pipefail

echo "=== pypx Droplet Provisioning ==="

# --- System updates ---
apt-get update && apt-get upgrade -y

# --- Swap (critical for 1GB droplet — Docker needs headroom) ---
if [ ! -f /swapfile ]; then
  echo "Setting up 1GB swap..."
  fallocate -l 1G /swapfile
  chmod 600 /swapfile
  mkswap /swapfile
  swapon /swapfile
  echo '/swapfile none swap sw 0 0' >> /etc/fstab
fi

# --- Docker ---
apt-get install -y ca-certificates curl gnupg
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc

echo \
  "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu \
  $(. /etc/os-release && echo "$VERSION_CODENAME") stable" | \
  tee /etc/apt/sources.list.d/docker.list > /dev/null

apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin

# Cap container logs by default: a json-file log has no limit, and the API logs
# one line per request. deploy/docker-compose.prod.yml sets the same limits per
# service; this covers containers started outside compose. The limit applies to
# containers created after the daemon restarts.
install -d -m 0755 /etc/docker
daemon_json='{"log-driver":"json-file","log-opts":{"max-size":"50m","max-file":"3"}}'
if [ -e /etc/docker/daemon.json ] && [ "$(cat /etc/docker/daemon.json)" != "$daemon_json" ]; then
  echo "/etc/docker/daemon.json exists with other settings; add the log-driver and log-opts from this script to it, then rerun" >&2
  exit 1
fi
echo "$daemon_json" > /etc/docker/daemon.json
systemctl enable docker
systemctl restart docker

# --- Firewall ---
# Only Cloudflare may reach 80/443, so the WAF, the rate-limit rule and the edge
# cache cannot be skipped by connecting to this address directly. The ranges are
# fetched, never typed here: a stale list would block part of Cloudflare's edge.
# Docker publishes ports through its own iptables chains, ahead of ufw's, so
# these ufw rules do not filter Caddy's published ports. The DigitalOcean cloud
# firewall in docs/cloudflare-setup.md does; create it before the DNS step below.
# SSH stays open to every address: the deploy workflow connects from GitHub-hosted
# runners, whose addresses change.
# Each list ends without a newline, so fetch them separately and join them.
cf_v4=$(curl -fsS https://www.cloudflare.com/ips-v4)
cf_v6=$(curl -fsS https://www.cloudflare.com/ips-v6)
cf_ranges="$cf_v4"$'\n'"$cf_v6"
cidr='^([0-9]{1,3}\.){3}[0-9]{1,3}/[0-9]{1,2}$|^[0-9a-fA-F:]+/[0-9]{1,3}$'
if [ "$(grep -cE "$cidr" <<<"$cf_ranges")" -lt 10 ] || grep -qvE "$cidr" <<<"$cf_ranges"; then
  echo "Cloudflare range list looks wrong; not changing the firewall:" >&2
  echo "$cf_ranges" >&2
  exit 1
fi
ufw allow 22/tcp
while read -r range; do
  ufw allow from "$range" to any port 80,443 proto tcp
done <<<"$cf_ranges"
ufw --force enable

# --- App directory ---
mkdir -p /opt/pypx
chmod 755 /opt/pypx

echo ""
echo "=== Provisioning complete ==="
echo "Next steps:"
echo "  1. Copy .env to /opt/pypx/.env"
echo "  2. Copy docker-compose.prod.yml to /opt/pypx/docker-compose.yml"
echo "  3. Copy Caddyfile to /opt/pypx/Caddyfile"
echo "  4. Run: cd /opt/pypx && docker compose up -d"
echo "     The API reports unhealthy until its first search index sync finishes"
echo "     (seconds when PyPI answers), so run it again if it stops at the API health check."
echo "     Later releases: the Deploy workflow runs release.sh, which also rolls back."
echo "  5. Create the DigitalOcean cloud firewall (docs/cloudflare-setup.md, \"Close the origin\") and attach it to this droplet"
echo "  6. Configure Cloudflare DNS (A record → $(curl -s ifconfig.me))"
echo "  7. Enable zone-level Authenticated Origin Pulls (docs/cloudflare-setup.md, \"Require the zone's client certificate\")"

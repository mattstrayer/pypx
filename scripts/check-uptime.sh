#!/usr/bin/env bash
set -euo pipefail

base_url="${1:-https://pypx.app}"
for path in / /api/health /packages/requests; do
  status=$(curl --silent --show-error --output /dev/null --write-out '%{http_code}' --max-time 20 "${base_url}${path}") || {
    echo "Request failed: ${path}" >&2
    exit 1
  }
  if [ "$status" != 200 ]; then
    echo "Unexpected HTTP status ${status}: ${path}" >&2
    exit 1
  fi
  echo "${path}: ${status}"
done

#!/usr/bin/env bash
# Requests the pages a visitor needs and exits 1 when any answers anything but
# 200, or does not answer. Every page is requested, so one report names them all.
#
#   scripts/check-uptime.sh [base-url]     default https://pypx.app
#
# A transient failure is retried first (UPTIME_RETRIES, default 2, waiting
# UPTIME_RETRY_DELAY seconds, default 5), so a one-off network error does not
# send an alert.
set -uo pipefail

base_url=${1:-https://pypx.app}
retries=${UPTIME_RETRIES:-2}
retry_delay=${UPTIME_RETRY_DELAY:-5}

body=$(mktemp)
trap 'rm -f "$body"' EXIT
failed=0

for path in / /api/health /packages/requests; do
  status=$(curl --silent --show-error --output "$body" --write-out '%{http_code}' \
    --max-time 20 --retry "$retries" --retry-delay "$retry_delay" --retry-all-errors \
    "${base_url}${path}") || status=000
  if [ "$status" = 200 ]; then
    echo "OK   ${path}: ${status}"
  else
    echo "FAIL ${path}: HTTP ${status}" >&2
    # /api/health names the failing check in its body.
    head -c 300 "$body" >&2
    echo >&2
    failed=1
  fi
done

exit "$failed"

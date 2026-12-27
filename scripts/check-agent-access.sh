#!/usr/bin/env bash
# check-agent-access.sh — verify the agent-facing .txt surface is reachable
# without bot challenges, across several unverified-bot and plain-client UAs.
# What this proves: unverified-bot UA + runner-IP traffic gets 200s with
# expected bodies and no Cloudflare challenge, right now, from this runner.
# What this does NOT prove: verified-bot (e.g. Cloudflare-verified crawler)
# handling, or behavior for IPs with poor reputation — runner IPs are clean.
# It also checks that Cloudflare's edge cache serves a repeat request for a
# package route (docs/cloudflare-setup.md, "Cache Rules"); without that rule every
# visit reaches the single origin server.
# Exit 0 = pass, 1 = blocked/challenged or not cached, 2 = network error (no block seen).
set -u

BASE="${PYPX_BASE_URL:-https://pypx.app}"

URLS=(
  "/llms.txt"
  "/api/packages/requests/summary.txt"
  "/api/search.txt?q=http&limit=3"
)

UAS=(
  "curl/8.6.0"
  "Mozilla/5.0 (compatible; ClaudeBot/1.0; +claudebot@anthropic.com)"
  "Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko); compatible; GPTBot/1.1; +https://openai.com/gptbot"
  "python-requests/2.32.0"
  "claude-code/2.0"
)

# Extra header per UA, aligned by index. Empty string = no extra header.
UA_EXTRA_HEADERS=(
  ""
  ""
  ""
  ""
  "Accept: text/markdown"
)

fail=0
net=0
for i in "${!UAS[@]}"; do
  ua="${UAS[$i]}"
  extra_header="${UA_EXTRA_HEADERS[$i]}"
  for path in "${URLS[@]}"; do
    url="${BASE}${path}"
    headers=$(mktemp)
    curl_args=(-sS -D "$headers" -A "$ua" -m 20 --retry 3 --retry-connrefused --retry-delay 2)
    if [ -n "$extra_header" ]; then
      curl_args+=(-H "$extra_header")
    fi
    body=$(curl "${curl_args[@]}" "$url")
    rc=$?
    if [ $rc -ne 0 ]; then
      echo "NETWORK FAIL rc=$rc  $url  [UA: $ua]"
      rm -f "$headers"
      net=1
      continue
    fi
    status=$(grep -E '^HTTP/' "$headers" | tail -1 | awk '{print $2}')
    ctype=$(grep -i '^content-type:' "$headers" | tr -d '\r' | awk '{print $2}')
    mitigated=$(grep -ci '^cf-mitigated:' "$headers")

    body_ok=1
    case "$path" in
      /llms.txt)
        grep -qi 'pypx' <<<"$body" || body_ok=0
        ;;
      */summary.txt)
        grep -qi 'name: requests' <<<"$body" || body_ok=0
        ;;
      */search.txt*)
        grep -qE '^#' <<<"$body" || body_ok=0
        ;;
    esac

    if [ "$status" != "200" ] || [ "$mitigated" != "0" ] \
       || [[ "$ctype" != text/plain* ]] \
       || [ "$body_ok" != "1" ] \
       || grep -qiE "just a moment|attention required|challenge-platform" <<<"$body"; then
      echo "BLOCKED  status=$status ctype=$ctype cf-mitigated=$mitigated body_ok=$body_ok  $url  [UA: $ua]"
      fail=1
    else
      extra=""
      if [ "$path" = "/llms.txt" ]; then
        ccs=$(grep -i '^cf-cache-status:' "$headers" | tr -d '\r' | awk '{print $2}')
        extra="  cf-cache-status=${ccs:-none}"
      fi
      echo "OK       $url  [UA: $ua]${extra}"
    fi
    rm -f "$headers"
  done
done

# Edge cache: the first request may miss, but one of the next two must be a HIT.
# A host that is not behind Cloudflare (a local stack) has no cf-ray header; skip.
cache_url="${BASE}/api/packages/requests"
cache_status=""
for attempt in 1 2 3; do
  raw=$(curl -sS -o /dev/null -D - -A "curl/8.6.0" -m 20 --retry 3 --retry-connrefused --retry-delay 2 "$cache_url")
  rc=$?
  if [ $rc -ne 0 ]; then
    echo "NETWORK FAIL rc=$rc  $cache_url"
    net=1
    cache_status="network-error"
    break
  fi
  headers=$(tr -d '\r' <<<"$raw")
  if ! grep -qi '^cf-ray:' <<<"$headers"; then
    cache_status="not-behind-cloudflare"
    break
  fi
  cache_status=$(awk -F': ' 'tolower($1)=="cf-cache-status" {print $2}' <<<"$headers")
  [ "$cache_status" = "HIT" ] && break
  sleep 1
done
case "$cache_status" in
  HIT) echo "OK       $cache_url  cf-cache-status=HIT" ;;
  network-error) ;;
  not-behind-cloudflare) echo "SKIP     $cache_url  not served by Cloudflare, cache not checked" ;;
  *)
    echo "NOT CACHED  $cache_url  cf-cache-status=${cache_status:-none} after 3 requests"
    fail=1
    ;;
esac

if [ "$fail" != "0" ]; then
  exit 1
elif [ "$net" != "0" ]; then
  exit 2
else
  exit 0
fi

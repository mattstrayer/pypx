#!/usr/bin/env bash
# Tests scripts/check-uptime.sh against a local server whose answers it controls.
# The monitor must pass on three 200s, fail on any other status or on no answer
# at all, report every failing page, and survive one transient 503.
#
#   bash scripts/check-uptime.test.sh
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
server_pid=
cleanup() {
  if [ -n "$server_pid" ]; then kill "$server_pid" 2>/dev/null; wait "$server_pid" 2>/dev/null || true; fi
  rm -rf "$work"
}
trap cleanup EXIT
failures=0
expect() { # description actual expected
  if [ "$2" = "$3" ]; then echo "PASS  $1"; else echo "FAIL  $1: got '$2', want '$3'" >&2; failures=$((failures + 1)); fi
}

# The server answers each path from $work/answers (one "path status" per line).
# A status written as "503,200" answers 503 once, then 200. It appends every
# requested path to $work/requests.
cat > "$work/server.py" <<'PY'
import http.server, os, sys

work = sys.argv[1]

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(os.path.join(work, "requests"), "a") as f:
            f.write(self.path + "\n")
        answers = {}
        with open(os.path.join(work, "answers")) as f:
            for line in f:
                path, status = line.split()
                answers[path] = status.split(",")
        statuses = answers.get(self.path, ["404"])
        status = int(statuses[0])
        if len(statuses) > 1:
            answers[self.path] = statuses[1:]
            with open(os.path.join(work, "answers"), "w") as f:
                f.write("".join(f"{p} {','.join(s)}\n" for p, s in answers.items()))
        body = b'{"status":"unavailable","checks":{"disk":"low"}}' if status != 200 else b"ok"
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass

server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
with open(os.path.join(work, "port"), "w") as f:
    f.write(str(server.server_port))
server.serve_forever()
PY
python3 "$work/server.py" "$work" &
server_pid=$!
until [ -s "$work/port" ]; do sleep 0.1; done
base="http://127.0.0.1:$(cat "$work/port")"

run() { # prints the exit status; output goes to $work/out
  : > "$work/requests"
  local status=0
  UPTIME_RETRIES=${UPTIME_RETRIES:-0} UPTIME_RETRY_DELAY=1 bash "$here/check-uptime.sh" "$base" > "$work/out" 2>&1 || status=$?
  echo "$status"
}
requested() { sort -u "$work/requests" | tr '\n' ' ' | sed 's/ $//'; }

printf '/ 200\n/api/health 200\n/packages/requests 200\n' > "$work/answers"
expect "three 200s exit status" "$(run)" 0
expect "three 200s requested paths" "$(requested)" "/ /api/health /packages/requests"

printf '/ 200\n/api/health 503\n/packages/requests 200\n' > "$work/answers"
expect "503 from /api/health exit status" "$(run)" 1
expect "503 report names the page and status" "$(grep -c 'FAIL /api/health: HTTP 503' "$work/out" || true)" 1
expect "503 report carries the health body" "$(grep -c '"disk":"low"' "$work/out" || true)" 1
expect "other pages are still requested" "$(requested)" "/ /api/health /packages/requests"

printf '/ 200\n/api/health 200\n/packages/requests 404\n' > "$work/answers"
expect "404 from the package page exit status" "$(run)" 1

printf '/ 500\n/api/health 200\n/packages/requests 502\n' > "$work/answers"
expect "two failing pages exit status" "$(run)" 1
expect "two failing pages are both reported" "$(grep -c '^FAIL' "$work/out" || true)" 2

printf '/ 301\n/api/health 200\n/packages/requests 200\n' > "$work/answers"
expect "a redirect is not a 200" "$(run)" 1

status=0
UPTIME_RETRIES=0 bash "$here/check-uptime.sh" "http://127.0.0.1:1" > "$work/out" 2>&1 || status=$?
expect "no answer exit status" "$status" 1
expect "no answer reports every page" "$(grep -c '^FAIL' "$work/out" || true)" 3

printf '/ 200\n/api/health 503,200\n/packages/requests 200\n' > "$work/answers"
expect "one transient 503 is retried and passes" "$(UPTIME_RETRIES=1 run)" 0

[ "$failures" -eq 0 ] && echo "all checks passed" || { echo "$failures check(s) failed" >&2; exit 1; }

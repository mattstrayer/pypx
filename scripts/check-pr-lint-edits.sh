#!/usr/bin/env bash
# check-pr-lint-edits.sh — show that editing a pull request's description
# leaves its PR Lint check passing.
#
# GitHub reads a commit as failing while it carries a cancelled check run, even
# after a newer run of the same check passed. PR Lint runs on each push and on
# each title or description edit. A concurrency group that cancels the run in
# progress would leave a pull request red, although its title passes, whenever
# its description is edited seconds after a push. This edits the description of
# an open pull request twice in a row, ending as it was. Both edits start PR
# Lint runs on the same head commit, as a push and an edit do. It then waits for
# those runs and checks that each one passed.
#
# Runs against GitHub, with the PR Lint workflow on the pull request's branch.
# The title must already pass PR Lint. Needs gh signed in with permission to
# edit the pull request.
#
#   scripts/check-pr-lint-edits.sh <pull request number> [owner/repo]
#
# Exit 0 = every run passed, 1 = a run was cancelled or failed, 2 = could not run the check.
set -u

pr=${1:-}
case $pr in
  '' | *[!0-9]*) echo "usage: $0 <pull request number> [owner/repo]" >&2; exit 2 ;;
esac
repo=${2:-$(gh repo view --json nameWithOwner --jq .nameWithOwner)} || { echo "could not tell which repository to use" >&2; exit 2; }

head=$(gh api "repos/$repo/pulls/$pr" --jq 'if .state == "open" then .head.sha else empty end') || exit 2
[ -n "$head" ] || { echo "pull request $pr is not open" >&2; exit 2; }
runs_path="repos/$repo/actions/workflows/pr-lint.yml/runs?head_sha=$head&event=pull_request&per_page=100"
before=$(gh api "$runs_path" --jq '[.workflow_runs[].id] | max // 0') || exit 2
new_runs='[.workflow_runs[] | select(.id > '"$before"')]'

# The bodies go as JSON strings so the description comes back byte for byte;
# command substitution would drop its trailing newlines.
marked=$(gh api "repos/$repo/pulls/$pr" --jq '{body: ((.body // "") + "\n\n<!-- check-pr-lint-edits -->")}') || exit 2
original=$(gh api "repos/$repo/pulls/$pr" --jq '{body: (.body // "")}') || exit 2
printf '%s' "$marked" | gh api -X PATCH "repos/$repo/pulls/$pr" --input - > /dev/null || exit 2
if ! printf '%s' "$original" | gh api -X PATCH "repos/$repo/pulls/$pr" --input - > /dev/null; then
  echo "could not put the description back; remove the check-pr-lint-edits comment from it by hand" >&2
  exit 2
fi
echo "edited the description of #$pr twice at $head; waiting for its PR Lint runs"

# GitHub starts each run a few seconds after its edit and a run takes about ten
# seconds, so this asks every 5 s for up to 5 minutes.
for _ in $(seq 60); do
  sleep 5
  progress=$(gh api "$runs_path" --jq "$new_runs"' | "\(length) \(map(select(.status == "completed")) | length)"') || continue
  read -r count finished <<< "$progress"
  if [ "$count" -ge 2 ] && [ "$finished" -eq "$count" ]; then
    results=$(gh api "$runs_path" --jq "$new_runs"' | .[] | "run \(.id): \(.conclusion)"') || exit 2
    printf '%s\n' "$results"
    if printf '%s\n' "$results" | grep -qv ': success$'; then exit 1; fi
    exit 0
  fi
done
echo "the PR Lint runs for the two edits did not finish within 5 minutes" >&2
exit 2

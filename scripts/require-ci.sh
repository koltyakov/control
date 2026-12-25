#!/usr/bin/env bash
# Waits for the CI run of a commit on main and fails unless it succeeded.
set -euo pipefail

commit=${1:?usage: require-ci.sh COMMIT}
deadline=$((SECONDS + ${CI_WAIT_SECONDS:-3600}))
while :; do
  # Scheduled runs only scan for vulnerabilities. A rerun updates its run.
  states=$(gh run list --workflow ci.yml --commit "$commit" --event push --limit 20 \
    --json status,conclusion,url --jq '.[] | "\(if .status == "completed" then .conclusion else "pending" end) \(.url)"')
  if grep -q '^success ' <<<"$states"; then
    echo "CI passed for $commit."
    exit 0
  fi
  if [ -n "$states" ] && ! grep -q '^pending ' <<<"$states"; then
    printf 'CI did not pass for %s:\n%s\nRerun its failed jobs, then rerun this workflow.\n' "$commit" "$states" >&2
    exit 1
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    echo "No finished CI run for $commit. Push the commit to main and wait for CI before releasing it." >&2
    exit 1
  fi
  sleep 30
done

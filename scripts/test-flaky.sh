#!/usr/bin/env bash
# Runs the race tests and repeats a few failed tests once. A test that passes
# the second time is reported as flaky instead of failing the run. Data races,
# panics and timeouts always fail, however the repeated test ends.
set -euo pipefail

GOTESTSUM_VERSION=${GOTESTSUM_VERSION:-v1.13.0}
output=$(mktemp -d)
trap 'rm -rf "$output"' EXIT

status=0
go run "gotest.tools/gotestsum@$GOTESTSUM_VERSION" \
  --format pkgname --packages "${TEST_PACKAGES:-./...}" \
  --rerun-fails=1 --rerun-fails-max-failures=5 --rerun-fails-report "$output/flaky.txt" \
  --jsonfile "$output/tests.json" -- -race "-timeout=${TEST_TIMEOUT:-900s}" || status=$?

if grep -q 'WARNING: DATA RACE' "$output/tests.json"; then
  echo "::error::The race detector reported a data race."
  exit 1
fi
if [ -s "$output/flaky.txt" ]; then
  echo "::warning::Some tests failed once; see the job summary."
  {
    echo '### Tests that failed at least once'
    echo '```'
    cat "$output/flaky.txt"
    echo '```'
  } | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
fi
exit "$status"

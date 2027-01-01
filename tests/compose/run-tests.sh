#!/bin/sh
set -eu
cd /workspace

case "${CONTROL_TEST_SUITE:-all}" in
    all)
        go vet ./...
        go test -race ./... -count=1 -timeout=300s
        go build -o /out/control ./cmd/control
        ;;
    root)
        # CI runs the core suite natively, without root. This repeats only the
        # test files that skip or expect something else when not run as root.
        files=$(grep -rlE 'Gete?uid\(\) != 0' --include='*_test.go' cmd internal)
        tests=$(sed -n 's/^func \(Test[A-Za-z0-9_]*\)(.*/\1/p' $files | paste -sd '|' -)
        packages=$(for file in $files; do echo "./${file%/*}"; done | sort -u)
        go test -race $packages -run "^($tests)\$" -count=1 -timeout=300s
        ;;
    e2e) ;;
    *) echo "CONTROL_TEST_SUITE must be all, root or e2e" >&2; exit 1 ;;
esac

# CONTROL_TEST_RUN optionally focuses the cross-container suite, e.g. '^TestManagedUpdate'.
# The image contains the compiled suite. Like go test, run it in its package directory.
cd tests/compose
exec /out/compose.test -test.v -test.count=1 -test.timeout=180s -test.run "${CONTROL_TEST_RUN:-.}"

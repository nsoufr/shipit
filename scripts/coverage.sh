#!/usr/bin/env bash
set -euo pipefail

mkdir -p "$VALIDATION_DIR"
report_dir=$(cd "$VALIDATION_DIR" && pwd -P)

case "$1" in
    packages)
        status=0
        bash scripts/source-inventory.sh | tee "$report_dir/coverage-sources.txt" || status=$?
        bash scripts/test-packages.sh -covermode=atomic -coverpkg=./... \
            -coverprofile="$report_dir/coverage-package-tests.out" || status=$?
        exit "$status"
        ;;
    combine)
        # Keep raw package, CLI test, and real CLI subprocess profiles.
        awk -v partial=1 -f scripts/coverage.awk \
            "$report_dir/coverage-package-tests.out" "$report_dir/coverage-cli-tests.out" \
            > "$report_dir/coverage-go-test.out"
        status=0
        awk -f scripts/coverage.awk "$report_dir/coverage-go-test.out" "$report_dir/coverage-cli.out" \
            > "$report_dir/coverage.out" 2> "$report_dir/coverage-gate.txt" || status=$?
        cat "$report_dir/coverage-gate.txt"
        go tool cover -func="$report_dir/coverage.out" | tee "$report_dir/coverage-functions.txt"
        exit "$status"
        ;;
esac

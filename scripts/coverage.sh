#!/usr/bin/env bash
set -euo pipefail

mkdir -p "$VALIDATION_DIR"
report_dir=$(cd "$VALIDATION_DIR" && pwd -P)
cli_data=$(mktemp -d "$report_dir/.cli-coverage.XXXXXXXX")
trap 'rm -rf "$cli_data"' EXIT

status=0
bash scripts/source-inventory.sh | tee "$report_dir/coverage-sources.txt" || status=$?

# Collect coverage for the whole module and recover counters from the real CLI subprocesses.
SHIPIT_COVERAGE_DIR="$cli_data" go test -count=1 -covermode=atomic -coverpkg=./... \
    -coverprofile="$report_dir/coverage-go-test.out" ./...
go tool covdata textfmt -i="$cli_data" -o="$report_dir/coverage-cli.out"

awk -f scripts/coverage.awk "$report_dir/coverage-go-test.out" "$report_dir/coverage-cli.out" \
    > "$report_dir/coverage.out" 2> "$report_dir/coverage-gate.txt" || status=$?
cat "$report_dir/coverage-gate.txt"
go tool cover -func="$report_dir/coverage.out" | tee "$report_dir/coverage-functions.txt"
exit "$status"

#!/usr/bin/env bash
set -euo pipefail

action=$1
stage=$2
mode=$3

case "$action" in
    compile)
        flags=()
        case "$mode" in
            test-race|test-cli-race) flags=(-race) ;;
            coverage) flags=(-cover -covermode=atomic -coverpkg=./...) ;;
        esac
        if [[ -n "$4" ]]; then
            flags+=(-overlay "$4")
        fi
        go build -buildvcs=false "${flags[@]}" -o "$stage/shipit" ./cmd/shipit
        go test -c "${flags[@]}" -o "$stage/shipit.test" ./cmd/shipit
        ;;
    run)
        if (( $$ != 1 )); then
            printf 'CLI fixtures require a fresh Docker PID namespace. Run make %s on the host.\n' "$mode" >&2
            exit 2
        fi
        read -r last_pid < /proc/sys/kernel/ns_last_pid
        printf 'CLI %s starts in a fresh Docker PID namespace (PID %d, last allocated PID %s).\n' "$mode" "$$" "$last_pid"
        export SHIPIT_TEST_CLI_BINARY="$stage/shipit"
        test_timeout=10m
        if [[ "$mode" == test-race ]]; then
            test_timeout=12m
        fi
        test_args=(-test.paniconexit0 "-test.timeout=$test_timeout" "-test.count=$5" "-test.run=$4" "${@:6}")
        case "$mode" in
            coverage)
                report_dir=$(cd -- "$VALIDATION_DIR" && pwd -P)
                export SHIPIT_COVERAGE_DIR="$stage/cli-counters"
                # The test binary also serves as launchctl and the synthetic harness.
                export GOCOVERDIR="$stage/test-counters"
                mkdir "$SHIPIT_COVERAGE_DIR" "$GOCOVERDIR"
                test_args+=("-test.coverprofile=$report_dir/coverage-cli-tests.out" "-test.gocoverdir=$GOCOVERDIR")
                (cd cmd/shipit && "$stage/shipit.test" "${test_args[@]}")
                go tool covdata textfmt -i="$SHIPIT_COVERAGE_DIR" -o="$report_dir/coverage-cli.out"
                ;;
            smoke-service-macos|smoke-shaping-handoff|smoke-released-build|smoke-overview-interactions|smoke-todoist-auth)
                mkdir -p "$VALIDATION_DIR"
                (cd cmd/shipit && "$stage/shipit.test" "${test_args[@]}" -test.v) | tee "$VALIDATION_DIR/$mode.txt"
                ;;
            test-cli|test-cli-race)
                cd cmd/shipit
                exec "$stage/shipit.test" "${test_args[@]}" -test.v
                ;;
            *)
                cd cmd/shipit
                exec "$stage/shipit.test" "${test_args[@]}"
                ;;
        esac
        ;;
esac

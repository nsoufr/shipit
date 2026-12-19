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
        if [[ "$mode" == release-journey ]]; then
            shopt -s nullglob
            releases=(bin/releases/*-"$5")
            if (( ${#releases[@]} != 1 )); then
                printf 'Run make release for the current commit before the release journey.\n' >&2
                exit 2
            fi
            (
                cd -- "${releases[0]}"
                if ! LC_ALL=C awk '
                    {
                        digest = substr($0, 1, 64)
                        separator = substr($0, 65, 2)
                        subject = substr($0, 67)
                        if (digest !~ /^[0-9a-fA-F]+$/ ||
                            (separator != "  " && separator != " *") ||
                            subject !~ /^(shipit-(linux|darwin)-(amd64|arm64)|RELEASE[.]txt)$/ ||
                            seen[subject]++)
                            exit 1
                    }
                    END { if (NR != 5) exit 1 }
                ' SHA256SUMS; then
                    printf '%s\n' 'Release checksum inventory must contain exactly one entry for each of the four executables and RELEASE.txt.' >&2
                    exit 2
                fi
                sha256sum --strict --check SHA256SUMS
                grep -Fx "commit=$5" RELEASE.txt
                binary="shipit-$(go env GOHOSTOS)-$(go env GOHOSTARCH)"
                install -m 0700 -- "$binary" "$stage/shipit"
                test "$("$stage/shipit" version)" = "shipit $(sed -n 's/^version=//p' RELEASE.txt)"
            )
        else
            go build -buildvcs=false "${flags[@]}" -o "$stage/shipit" ./cmd/shipit
        fi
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
        pattern=$4
        if [[ "$mode" == test-race ]]; then
            test_timeout=12m
            # Deal every listed test to exactly one shard by its position.
            shard=${6%/*} shards=${6#*/}
            listed=$(cd cmd/shipit && "$stage/shipit.test" -test.list '.*')
            mapfile -t tests < <(grep -E '^(Test|Example|Fuzz)' <<< "$listed")
            selected=()
            for ((i=shard-1; i<${#tests[@]}; i+=shards)); do
                selected+=("${tests[i]}")
            done
            if (( ${#selected[@]} == 0 )); then
                printf 'CLI %s shard %s selects no tests.\n' "$mode" "$6" >&2
                exit 2
            fi
            printf 'CLI %s shard %s runs %d of %d tests.\n' "$mode" "$6" "${#selected[@]}" "${#tests[@]}"
            pattern="^($(IFS='|'; printf '%s' "${selected[*]}"))\$"
        fi
        test_args=(-test.paniconexit0 "-test.timeout=$test_timeout" "-test.count=$5" "-test.run=$pattern")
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
            smoke-service-macos|smoke-flow|smoke-overview-interactions|smoke-todoist-auth|release-journey)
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

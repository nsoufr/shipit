#!/usr/bin/env bash
set -euo pipefail

mode=$1
shift
compose=("$@")
overlay=
pattern=
count=1
case "$mode" in
    check-count|test-cli|test-cli-race)
        count=${CLI_TEST_COUNT-1}
        if [[ ! "$count" =~ ^[0123456789]{1,10}$ ]] || (( 10#$count < 1 || 10#$count > 2147483647 )); then
            printf 'CLI_TEST_COUNT must be a positive decimal integer of at most 10 digits, from 1 through 2147483647.\n' >&2
            exit 2
        fi
        if [[ "$mode" == check-count ]]; then
            exit 0
        fi
        count=$((10#$count))
        overlay=${CLI_TEST_OVERLAY:-}
        pattern=${CLI_TEST_RUN:-}
        ;;
    smoke-service-macos)
        pattern='^TestLaunchdCLISmoke$'
        ;;
esac

mkdir -p .shipit-dev
stage=$(mktemp -d .shipit-dev/cli-tests.XXXXXXXXXXXX)
workspace_stage="/workspace/$stage"
active_pid=
active_container=

wait_for_cleanup() {
    local pid=$1 elapsed
    for ((elapsed=0; elapsed<50; elapsed++)); do
        if ! kill -0 "$pid" 2>/dev/null; then
            wait "$pid"
            return
        fi
        sleep .1
    done
    kill -KILL "$pid" 2>/dev/null || :
    wait "$pid"
}

cleanup() {
    trap '' INT TERM
    # An interrupted Compose client can leave the named container running.
    if [[ -n "$active_container" ]]; then
        if [[ -n "$active_pid" ]]; then
            kill -TERM "$active_pid" 2>/dev/null || :
            wait_for_cleanup "$active_pid" || :
        fi
        docker rm --force "$active_container" >&2 &
        if ! wait_for_cleanup "$!"; then
            local remaining="$stage/remaining-container"
            docker ps --all --quiet --filter "name=^/$active_container$" > "$remaining" &
            if ! wait_for_cleanup "$!" || [[ -s "$remaining" ]]; then
                printf 'Could not confirm removal of %s. Staged files retained at %s.\n' "$active_container" "$stage" >&2
                return
            fi
        fi
    fi
    rm -rf -- "$stage"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

run_stage() {
    local action=$1 suffix=$2 status=0
    shift 2
    active_container="shipit-cli-${stage##*.}-$suffix"
    "${compose[@]}" run --rm --no-deps --pull never -T -e VALIDATION_DIR --name "$active_container" \
        checks bash scripts/cli-test-stage.sh "$action" "$workspace_stage" "$mode" "$@" &
    active_pid=$!
    wait "$active_pid" || status=$?
    active_pid=
    active_container=
    return "$status"
}

# Keep the same binaries until all requested fresh execution containers exit.
run_stage compile build "$overlay"
status=0
for ((iteration=1; iteration<=count; iteration++)); do
    printf 'CLI %s run %d/%d.\n' "$mode" "$iteration" "$count"
    run_stage run "$iteration" "$pattern" 1 || status=$?
done
exit "$status"

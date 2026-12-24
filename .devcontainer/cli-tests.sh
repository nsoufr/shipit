#!/usr/bin/env bash
set -euo pipefail

mode=$1
shift
compose=("$@")
overlay=
pattern=
count=1
race_shards=4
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
    smoke-daemon-lifecycle)
        pattern='^TestDaemon(LifecycleCLISmoke|AutostartRaceCLI)$'
        ;;
    smoke-flow)
        pattern='^Test(ExampleFlow.*|AutopilotHarnessReportsThroughCLI|PhaseScriptCLI|PhaseWatcherCLI|ClaimReleaseCLISmoke)$'
        ;;
    smoke-todoist-auth)
        pattern='^TestTodoistOAuthCLISmoke$'
        ;;
    smoke-overview-interactions)
        pattern='^TestOverview(Interaction|NativeSession)CLISmoke$'
        ;;
    release-journey)
        release_commit=$(git rev-parse --verify 'HEAD^{commit}')
        pattern='^Test(RepositoryOnboardingCLISmoke|OnboardingReplayAndPartialSkills|OverviewNativeSessionCLISmoke|AutopilotHarnessReportsThroughCLI|PhaseWatcherCLI|ClaimReleaseCLISmoke|TADHistoricalCLISmoke|DailyReportsCLIScheduled|MetricsCLISmoke)$'
        ;;
esac

mkdir -p .shipit-dev
stage=$(mktemp -d .shipit-dev/cli-tests.XXXXXXXXXXXX)
workspace_stage="/workspace/$stage"
active_pid=
active_container=
retain_stage=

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

remove_active_container() {
    if [[ -n "$active_pid" ]]; then
        kill -TERM "$active_pid" 2>/dev/null || :
        wait_for_cleanup "$active_pid" || :
    fi
    local removal_log="$stage/removal.log" remaining="$stage/remaining-container"
    docker rm --force "$active_container" > "$removal_log" 2>&1 &
    if ! wait_for_cleanup "$!"; then
        docker ps --all --quiet --filter "name=^/$active_container$" > "$remaining" &
        if ! wait_for_cleanup "$!" || [[ -s "$remaining" ]]; then
            cat "$removal_log" >&2
            printf 'Could not confirm removal of %s. Staged files retained at %s.\n' "$active_container" "$stage" >&2
            retain_stage=1
        fi
    fi
    active_container=
    [[ -z "$retain_stage" ]]
}

cleanup() {
    trap '' INT TERM
    if [[ -n "$active_container" ]]; then
        remove_active_container || :
    fi
    if [[ -z "$retain_stage" ]]; then
        rm -rf -- "$stage"
    fi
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
    # A signaled client can leave its container running. Stop the sequence
    # and let the exit trap remove the current container before the stage.
    if (( status >= 128 )); then
        exit "$status"
    fi
    if (( status != 0 )); then
        remove_active_container || exit "$status"
    fi
    active_container=
    return "$status"
}

# Keep the same binaries until all requested fresh execution containers exit.
if [[ "$mode" == release-journey ]]; then
    run_stage compile build "" "$release_commit"
else
    run_stage compile build "$overlay"
fi
status=0
for ((iteration=1; iteration<=count; iteration++)); do
    printf 'CLI %s run %d/%d.\n' "$mode" "$iteration" "$count"
    if [[ "$mode" == test-race ]]; then
        # The full race suite outgrew one process's time budget. Each shard
        # has its own process, PID namespace and unchanged budget.
        for ((shard=1; shard<=race_shards; shard++)); do
            run_stage run "$iteration-$shard" "$pattern" 1 "$shard/$race_shards" || status=$?
        done
    else
        run_stage run "$iteration" "$pattern" 1 || status=$?
    fi
done
exit "$status"

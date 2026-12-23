#!/usr/bin/env bash
set -euo pipefail

# Test the host Make entry points with a disposable checkout and a fake Docker.
# The fake records actual argv and stores state in the runner's real staging dir.
sandbox=$(mktemp -d)
trap 'rm -rf -- "$sandbox"' EXIT
mkdir "$sandbox/.devcontainer" "$sandbox/bin" "$sandbox/padded-wc"
cp Makefile "$sandbox/"
cp .devcontainer/{cli-tests,prepare}.sh .devcontainer/compose.yaml.in "$sandbox/.devcontainer/"
cd "$sandbox"
cat >> Makefile <<'MAKE'

recursive-focused:
	$(MAKE) --no-print-directory test-cli
MAKE
export PATH="$sandbox/bin:$PATH"
export RUNNER_JOURNAL="$sandbox/journal" RUNNER_ACTIVE="$sandbox/active-container"
RUNNER_HOST_WC=$(command -v wc)
export RUNNER_HOST_WC
unset MAKEFLAGS MFLAGS GNUMAKEFLAGS MAKEOVERRIDES MAKELEVEL SHIPIT_DEVCONTAINER
unset CLI_TEST_RUN CLI_TEST_OVERLAY CLI_TEST_COUNT RUNNER_INTERRUPT

# Apple wc pads its stdin line count, even without a filename.
cat > padded-wc/wc <<'WC'
#!/usr/bin/env bash
set -euo pipefail
if [[ $# == 1 && $1 == -l ]]; then
    count=$("$RUNNER_HOST_WC" -l)
    printf ' %7d\n' "$count"
else
    exec "$RUNNER_HOST_WC" "$@"
fi
WC
chmod +x padded-wc/wc

cat > bin/docker <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
    rm)
        if [[ -s "$RUNNER_ACTIVE" && "$3" == "$(<"$RUNNER_ACTIVE")" ]]; then
            : > "$RUNNER_ACTIVE"
            printf 'removed interrupted execution\n' >> "$RUNNER_JOURNAL"
            exit 0
        fi
        exit 1
        ;;
    ps) exit 0 ;;
esac
while [[ "$1" != build && "$1" != run ]]; do shift; done
if [[ "$1" == build ]]; then
    printf 'build\n' >> "$RUNNER_JOURNAL"
    exit
fi
container=
while [[ "$1" != checks ]]; do
    if [[ "$1" == --name ]]; then
        container=$2
        shift
    fi
    shift
done
shift
if [[ "$1" == make ]]; then
    printf 'checks %s\n' "${*:2}" >> "$RUNNER_JOURNAL"
    exit
fi
[[ "$1" == bash && "$2" == scripts/cli-test-stage.sh ]]
shift 2
stage=${2#/workspace/}
case "$1" in
    compile)
        printf 'compile %s <%s>\n' "$3" "$4" >> "$RUNNER_JOURNAL"
        touch "$stage/binary"
        ;;
    run)
        [[ -f "$stage/binary" ]]
        printf 'run %s <%s> <%s>%s\n' "$3" "$4" "$5" "${6:+ <$6>}" >> "$RUNNER_JOURNAL"
        printf 'run\n' >> "$stage/runs"
        if [[ ( "$4" == "$RUNNER_FAIL_PATTERN" || "${6:-}" == "${RUNNER_FAIL_SHARD:-none}" ) && $(wc -l < "$stage/runs") -eq 2 ]]; then
            if [[ "${RUNNER_INTERRUPT:-}" == 1 ]]; then
                printf '%s' "$container" > "$RUNNER_ACTIVE"
                exit 130
            fi
            printf 'intentional execution failure\n' >&2
            exit 37
        fi
        ;;
    *) exit 90 ;;
esac
DOCKER
chmod +x bin/docker
export RUNNER_FAIL_PATTERN='^Selected$/^failing_leaf$'

failures=0
check() {
    local label=$1 expected_status=$2 expected_journal=$3 actual_status=0 actual_journal
    shift 3
    : > "$RUNNER_JOURNAL"
    : > "$RUNNER_ACTIVE"
    rm -f expanded
    "$@" > output 2>&1 || actual_status=$?
    actual_journal=$(cat -- "$RUNNER_JOURNAL")
    if [[ "$actual_status" != "$expected_status" || "$actual_journal" != "$expected_journal" ]]; then
        printf 'FAIL %s (exit %s, expected %s):\n' "$label" "$actual_status" "$expected_status"
        diff -u <(printf '%s\n' "$expected_journal") <(printf '%s\n' "$actual_journal") || true
        cat output
        failures=1
    else
        printf 'PASS %s\n' "$label"
    fi
    if compgen -G '.shipit-dev/cli-tests.*' > /dev/null || [[ -e expanded || -s "$RUNNER_ACTIVE" ]]; then
        printf 'FAIL %s: staged files or a container were left behind, or Make evaluated an input\n' "$label"
        failures=1
    fi
}

selector='^Selected$/^anchored_leaf$|$(shell touch expanded)'
overlay='fixture$leaf $(shell touch expanded).json'
for target in test-cli test-cli-race; do
    expected=$(printf 'build\ncompile %s <%s>\nrun %s <%s> <1>' "$target" "$overlay" "$target" "$selector")
    check "$target command-line literals" 0 "$expected" \
        make "$target" "CLI_TEST_RUN=$selector" "CLI_TEST_OVERLAY=$overlay"
    check "$target environment literals" 0 "$expected" \
        env "CLI_TEST_RUN=$selector" "CLI_TEST_OVERLAY=$overlay" make "$target"
done
expected=$(printf 'build\ncompile test-cli <%s>\nrun test-cli <%s> <1>' "$overlay" "$selector")
check 'recursive Make command-line literals' 0 "$expected" \
    make recursive-focused "CLI_TEST_RUN=$selector" "CLI_TEST_OVERLAY=$overlay"

check_repetitions() {
    local suffix=$1 expected
    expected=$(printf '%s\n' 'build' 'compile test-cli <>' \
        "run test-cli <$RUNNER_FAIL_PATTERN> <1>" "run test-cli <$RUNNER_FAIL_PATTERN> <1>" "run test-cli <$RUNNER_FAIL_PATTERN> <1>")
    check "three independent executions, one compile, middle failure retained$suffix" 2 "$expected" \
        make test-cli 'CLI_TEST_COUNT=0003' "CLI_TEST_RUN=$RUNNER_FAIL_PATTERN"

    expected=$(printf '%s\n' 'build' 'compile test-cli <>' \
        "run test-cli <$RUNNER_FAIL_PATTERN> <1>" "run test-cli <$RUNNER_FAIL_PATTERN> <1>" 'removed interrupted execution')
    check "interrupted client cleans its container and stops remaining runs$suffix" 2 "$expected" \
        env RUNNER_INTERRUPT=1 make test-cli CLI_TEST_COUNT=3 "CLI_TEST_RUN=$RUNNER_FAIL_PATTERN"
}
check_repetitions ''
PATH="$sandbox/padded-wc:$PATH" check_repetitions ' (Apple wc format)'

for count in '' 0 -1 1.5 1x '+2' '2+2' 2147483648 18446744073709551617 '$(shell touch expanded)'; do
    check "invalid count <$count> before Docker work" 2 '' make test-cli "CLI_TEST_COUNT=$count"
done
check 'invalid environment count before Docker work' 2 '' env 'CLI_TEST_COUNT=bad' make test-cli-race

expected=$(printf '%s\n' 'build' 'checks --no-print-directory test-packages' 'compile test <>' 'run test <> <1>' \
    'checks --no-print-directory test-race-packages' 'compile test-race <>' \
    'run test-race <> <1> <1/4>' 'run test-race <> <1> <2/4>' 'run test-race <> <1> <3/4>' 'run test-race <> <1> <4/4>' \
    'checks --no-print-directory coverage-packages' 'compile coverage <>' 'run coverage <> <1>' 'checks --no-print-directory coverage-combine' \
    'compile smoke-daemon-lifecycle <>' 'run smoke-daemon-lifecycle <^TestDaemon(LifecycleCLISmoke|AutostartRaceCLI)$> <1>')
check 'full CLI gates ignore focused inputs' 0 "$expected" \
    make test test-race coverage smoke-daemon-lifecycle "CLI_TEST_RUN=$selector" "CLI_TEST_OVERLAY=$overlay" 'CLI_TEST_COUNT=bad'

expected=$(printf '%s\n' 'build' 'checks --no-print-directory test-race-packages' 'compile test-race <>' \
    'run test-race <> <1> <1/4>' 'run test-race <> <1> <2/4>' 'run test-race <> <1> <3/4>' 'run test-race <> <1> <4/4>')
check 'a failed race shard fails the gate after the remaining shards run' 2 "$expected" \
    env RUNNER_FAIL_SHARD=2/4 make test-race

expected=$(printf '%s\n' 'build' \
    'checks --no-print-directory smoke-foundation' 'checks --no-print-directory smoke-store' \
    'checks --no-print-directory smoke-tracking' 'checks --no-print-directory smoke-history' \
    'checks --no-print-directory smoke-relationships' 'checks --no-print-directory smoke-workflow' \
    'checks --no-print-directory smoke-daemon' 'checks --no-print-directory smoke-tracking-api' \
    'checks --no-print-directory smoke-cli' 'checks --no-print-directory smoke-evidence' \
    'checks --no-print-directory smoke-workflow-cli' \
    'compile smoke-daemon-lifecycle <>' 'run smoke-daemon-lifecycle <^TestDaemon(LifecycleCLISmoke|AutostartRaceCLI)$> <1>' \
    'checks --no-print-directory smoke-inbox' 'checks --no-print-directory smoke-inbox-cli' 'checks --no-print-directory smoke-execution-control' \
    'checks --no-print-directory smoke-reservations' 'checks --no-print-directory smoke-eligibility' \
    'checks --no-print-directory smoke-admission' 'checks --no-print-directory smoke-run-intent' \
    'checks --no-print-directory smoke-execution-recovery' 'checks --no-print-directory smoke-owned-resources' \
    'checks --no-print-directory smoke-harness-process' 'checks --no-print-directory smoke-codex-adapter' \
    'checks --no-print-directory smoke-claude-adapter' \
    'checks --no-print-directory smoke-native-session' \
    'checks --no-print-directory smoke-skills' \
    'checks --no-print-directory smoke-onboarding' \
    'checks --no-print-directory smoke-scm-observation' \
    'checks --no-print-directory smoke-scm-publication' \
    'checks --no-print-directory smoke-tad-history' \
    'checks --no-print-directory smoke-todoist' \
    'checks --no-print-directory smoke-todoist-reconciliation' \
    'checks --no-print-directory smoke-metrics' \
    'checks --no-print-directory smoke-daily-reports' \
    'checks --no-print-directory smoke-overview' \
    'compile smoke-overview-interactions <>' 'run smoke-overview-interactions <^TestOverview(Interaction|NativeSession)CLISmoke$> <1>' \
    'compile smoke-todoist-auth <>' 'run smoke-todoist-auth <^TestTodoistOAuthCLISmoke$> <1>' \
    'compile smoke-flow <>' 'run smoke-flow <^Test(ExampleFlow.*|AutopilotHarnessReportsThroughCLI|PhaseScriptCLI|PhaseWatcherCLI|ClaimReleaseCLISmoke)$> <1>')
check 'recursive smoke ignores focused inputs' 0 "$expected" \
    make smoke "CLI_TEST_RUN=$selector" "CLI_TEST_OVERLAY=$overlay" 'CLI_TEST_COUNT=bad'

exit "$failures"

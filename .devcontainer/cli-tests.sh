#!/usr/bin/env bash
set -euo pipefail

mode=$1
shift
checks=("$@")
mkdir -p .shipit-dev
stage=$(mktemp -d .shipit-dev/cli-tests.XXXXXXXX)
trap 'rm -rf -- "$stage"' EXIT
workspace_stage="/workspace/$stage"

overlay=
pattern=
count=1
case "$mode" in
    test-cli|test-cli-race)
        overlay=${CLI_TEST_OVERLAY:-}
        pattern=${CLI_TEST_RUN:-}
        count=${CLI_TEST_COUNT:-1}
        ;;
    smoke-service-macos)
        pattern='^TestLaunchdCLISmoke$'
        ;;
esac

# Compilation and execution use separate one-shot Docker PID namespaces.
"${checks[@]}" bash scripts/cli-test-stage.sh compile "$workspace_stage" "$mode" "$overlay"
"${checks[@]}" bash scripts/cli-test-stage.sh run "$workspace_stage" "$mode" "$pattern" "$count"

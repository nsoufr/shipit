#!/bin/sh
# Exercise the example with synthetic CLI and GitHub responses.
set -eu
example=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
jq -e '[.phases[].name] == ["backlog", "shaping", "build", "qa", "ship", "tad"] and .done == "ship"
    and all(.phases[] | .autopilot? | select(. != null); .default == "off")' "$example/shipit.flow.json" >/dev/null
jq -e '
    .launch.codex as $profile |
    $profile.default.approval == "never" and
    ($profile.phases | keys | length) == 6 and
    ([$profile.phases | to_entries[] | select(.value.sandbox == "workspace-write") | .key] == ["build"]) and
    all($profile.phases[]; .sandbox == "workspace-write" or .sandbox == "read-only")' "$example/launch.json" >/dev/null
for path in $(jq -r '.phases[].skills[]' "$example/shipit.flow.json"); do
    test -f "$example/../../internal/skills/bundle/$path"
done
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
export FIXTURE="$fixture"
export SHIPIT_BIN="$fixture/shipit"
export SHIPIT_PROJECT_ID=fixture-project
export SHIPIT_TASK_ID=fixture-card
export FIXTURE_SHA=0123456789abcdef0123456789abcdef01234567
export PATH="$fixture:$PATH"

cat > "$SHIPIT_BIN" <<'SCRIPT'
#!/bin/sh
set -eu
test "$1" = --json
test "$2" = task
case "$3" in
    get) cat "$FIXTURE/card" ;;
    report) printf '%s\n' "$@" > "$FIXTURE/report" ;;
    *) exit 99 ;;
esac
SCRIPT
cat > "$fixture/gh" <<'SCRIPT'
#!/bin/sh
set -eu
case "$1 $2" in
    "pr view") cat "$FIXTURE/pr" ;;
    "pr merge") printf '%s\n' "$@" > "$FIXTURE/merge" ;;
    "api --hostname")
        case " $* " in
            *"/deployments/17/statuses "*) cat "$FIXTURE/deployment-status" ;;
            *"/deployments "*) cat "$FIXTURE/deployments" ;;
            *"/commits/$FIXTURE_SHA/status "*) cat "$FIXTURE/checks" ;;
            *) exit 99 ;;
        esac
        ;;
    *) exit 99 ;;
esac
SCRIPT
chmod +x "$SHIPIT_BIN" "$fixture/gh"

pr=https://github.com/example/widgets/pull/23
write_card() {
    printf '{"pr_url":"%s","status":"%s","revision":9}\n' "$pr" "$1" > "$fixture/card"
    rm -f "$fixture/report"
}
watch() {
    "$example/observe-github" "$1" production production/smoke
}
expect_report() {
    grep -Fx -- "$1" "$fixture/report" >/dev/null
    grep -Fx -- 9 "$fixture/report" >/dev/null
    grep -Fx -- "$SHIPIT_PROJECT_ID" "$fixture/report" >/dev/null
    grep -Fx -- "$SHIPIT_TASK_ID" "$fixture/report" >/dev/null
}

write_card waiting_for_user
printf '{"url":"%s","state":"OPEN"}\n' "$pr" > "$fixture/pr"
watch delivery
test ! -e "$fixture/report"
printf '{"url":"%s","state":"MERGED","mergeCommit":{"oid":"%s"}}\n' "$pr" "$FIXTURE_SHA" > "$fixture/pr"
watch delivery
expect_report running
test "$(grep -c -- --to-phase "$fixture/report")" -eq 0

write_card running
printf '[{"id":17,"sha":"unrelated","environment":"production"}]\n' > "$fixture/deployments"
watch delivery
test ! -e "$fixture/report"
printf '[{"id":17,"sha":"%s","environment":"production"}]\n' "$FIXTURE_SHA" > "$fixture/deployments"
printf '[{"state":"failure"}]\n' > "$fixture/deployment-status"
watch delivery
expect_report failed

write_card running
printf '[{"state":"success","created_at":"2026-01-02T03:00:00Z"}]\n' > "$fixture/deployment-status"
watch delivery
expect_report tad
expect_report complete
expect_report queued

write_card queued
printf '{"sha":"%s","statuses":[{"context":"production/smoke","state":"success","updated_at":"2026-01-02T02:00:00Z"}]}\n' "$FIXTURE_SHA" > "$fixture/checks"
watch verify
test ! -e "$fixture/report"
printf '{"sha":"%s","statuses":[{"context":"production/smoke","state":"success","updated_at":"2026-01-02T04:00:00Z"}]}\n' "$FIXTURE_SHA" > "$fixture/checks"
watch verify
test ! -e "$fixture/report"
printf '{"sha":"%s","statuses":[{"context":"production/smoke","state":"success","updated_at":"2026-01-02T03:01:00Z"},{"context":"production/smoke/1h","state":"success","updated_at":"2026-01-02T03:59:00Z"},{"context":"production/smoke/1d","state":"success","updated_at":"2026-01-03T03:00:00Z"}]}\n' "$FIXTURE_SHA" > "$fixture/checks"
watch verify
test ! -e "$fixture/report"
sed 's/03:59:00/04:00:00/' "$fixture/checks" > "$fixture/checks.next"
mv "$fixture/checks.next" "$fixture/checks"
watch verify
expect_report complete

test ! -e "$fixture/merge"
"$example/merge-github" "$pr" "$FIXTURE_SHA"
grep -Fx -- --match-head-commit "$fixture/merge" >/dev/null
grep -Fx -- "$FIXTURE_SHA" "$fixture/merge" >/dev/null
if "$example/merge-github" "$pr" invalid; then exit 1; fi
printf '%s\n' 'Synthetic merge, deployment and post-deploy checks passed.'

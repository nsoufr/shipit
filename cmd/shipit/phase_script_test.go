package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestPhaseScriptCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	bin := filepath.Join(f.root, "providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	prompt := filepath.Join(f.root, "skill-input")
	barrier := filepath.Join(f.root, "release-harness")
	harness := fmt.Sprintf(`#!/bin/sh
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write, danger-full-access]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
esac
set -eu
test "$4" = --sandbox=danger-full-access
cat >%s
while [ ! -e %s ]; do sleep 0.02; done
printf '%%s\n' '{"type":"thread.started","thread_id":"00000000-0000-0000-0000-000000000001"}' '{"type":"turn.started"}' '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`, quoteBuildFixtureArg(prompt), quoteBuildFixtureArg(barrier))
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(harness), 0700))
	start := func() func(os.Signal) cliResult {
		daemon := f.command(t, "daemon")
		daemon.Env = append(daemon.Env, "PATH="+bin+":"+os.Getenv("PATH"), "SCRIPT_FIXTURE_USER_ENV=present", "SHIPIT_BUILD_TOKEN_FIXTURE=private")
		return startCLIDaemon(t, daemon, f.run)
	}
	stop := start()
	cmd := f.command(t, append([]string{"--json", "init", "--no-service"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	owner := string(registered.Owner)
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "---\nname: inspect\ndescription: Synthetic fixture\n---\nInspect input.\n")
	marker := filepath.Join(f.root, "script invocations")
	receipt := filepath.Join(f.root, "run receipt")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
test "$SCRIPT_FIXTURE_USER_ENV" = present
test -z "${SHIPIT_BUILD_TOKEN_FIXTURE+x}"
test "$PWD" = %s
if [ ! -e %s ]; then
    "$SHIPIT_BIN" --json flow run --project-id "$SHIPIT_PROJECT_ID" --phase "$SHIPIT_PHASE" --input '{"ticket":"synthetic-53"}' >%s
fi
printf '%%s %%s\n' "$SHIPIT_PROJECT_ID" "$SHIPIT_PHASE" >>%s
head -c 70000 /dev/zero | tr '\000' a
exec sleep 120
`, quoteBuildFixtureArg(repo), quoteBuildFixtureArg(receipt), quoteBuildFixtureArg(receipt), quoteBuildFixtureArg(marker))
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "discover"), []byte(script), 0700))
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"test":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"./discover","default":"on"}},{"name":"done"}],"done":"done"}},"projects":{"`+owner+`":{"flow":"test","launch":{"codex":{"default":{"sandbox":"danger-full-access"}}}}}}`)
	successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "on", "--phase", "intake", "--project-id", owner)
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "fixture")

	runArgs := []string{"flow", "run", "--project-id", owner, "--phase", "intake"}
	waitFile := func(path string, ready func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			data, _ := os.ReadFile(path)
			if ready(string(data)) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing expected fixture output in %s: %q", path, data)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	waitFile(prompt, func(data string) bool { return strings.Contains(data, `{"ticket":"synthetic-53"}`) })
	waitFile(marker, func(data string) bool { return data == owner+" intake\n" })
	raw, err := os.ReadFile(receipt)
	sessionOK(t, err)
	var run daemon.PhaseRunReceipt
	if err := json.Unmarshal(raw, &run); err != nil || !run.RunID.Valid() {
		t.Fatalf("invalid script run receipt: %q %v", raw, err)
	}
	jsonError(t, f.call(t, append([]string{"--json"}, append(runArgs, "--input", `{"full":true}`)...)...), 4, "phase_capacity")
	writeOnboardingFile(t, barrier, "")
	deadline := time.Now().Add(8 * time.Second)
	for {
		got := f.call(t, append(runArgs, "--input", `{"next":true}`)...)
		if got.code == 0 && strings.Contains(got.out, "Phase run run_") {
			break
		}
		if got.code != 4 || time.Now().After(deadline) {
			t.Fatalf("slot did not release after harness completion: %+v", got)
		}
		time.Sleep(25 * time.Millisecond)
	}
	log := filepath.Join(f.data, "phase-scripts", owner, "intake", "latest.log")
	waitFile(log, func(data string) bool { return len(data) == 64<<10 && strings.Trim(data, "a") == "" })
	page := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", owner)
	if len(page.Items) != 0 {
		t.Fatalf("cardless run created a card: %+v", page.Items)
	}
	state := successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "off", "--phase", "intake", "--project-id", owner)
	if state.Enabled {
		t.Fatal("autopilot stayed on")
	}
	snapshot := filepath.Join(filepath.Dir(log), "script")
	deadline = time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(snapshot); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("script did not stop and release its snapshot")
		}
		time.Sleep(25 * time.Millisecond)
	}
	state = successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "on", "--phase", "intake", "--project-id", owner)
	if !state.Enabled {
		t.Fatal("autopilot stayed off")
	}
	waitFile(marker, func(data string) bool { return data == strings.Repeat(owner+" intake\n", 2) })
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop: %+v", got)
	}
	stop = start()
	waitFile(marker, func(data string) bool { return data == strings.Repeat(owner+" intake\n", 3) })

	// Interrupt a real cardless attempt after its launch intent. Releasing it
	// by the run named in the inbox must free the only slot after restart.
	sessionOK(t, os.Remove(barrier))
	interrupted := successJSON[daemon.PhaseRunReceipt](t, f, append(runArgs, "--input", `{"interrupt":true}`)...)
	waitFile(prompt, func(data string) bool { return strings.Contains(data, `{"interrupt":true}`) })
	if got := stop(syscall.SIGKILL); got.code == 0 {
		t.Fatalf("expected a forced daemon exit: %+v", got)
	}
	stop = start()
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--project-id", owner)
	found := false
	for _, item := range inbox.Items {
		if item.Kind == tracking.InboxInterruptedRun && item.TaskID == "" && item.Provenance.Reference == string(interrupted.RunID) {
			found = strings.Contains(item.ActionHint, "flow release-claim") && strings.Contains(item.ActionHint, string(interrupted.RunID))
		}
	}
	if !found {
		t.Fatalf("cardless interruption is missing release instructions: %+v", inbox)
	}
	jsonError(t, f.call(t, append([]string{"--json"}, append(runArgs, "--input", "{}")...)...), 4, "phase_capacity")
	release := []string{"--json", "flow", "release-claim", "--project-id", owner, "--run-id", string(interrupted.RunID),
		"--actor", "fixture", "--note", "The synthetic harness has exited.", "--resolve-inbox"}
	jsonError(t, f.call(t, release...), 6, "claim_process_live")
	writeOnboardingFile(t, barrier, "")
	deadline = time.Now().Add(8 * time.Second)
	for {
		got := f.call(t, release...)
		if got.code == 0 {
			var receipt daemon.ClaimReleaseReceipt
			sessionOK(t, json.Unmarshal([]byte(got.out), &receipt))
			if receipt.Release.RunID != interrupted.RunID || !receipt.Release.InboxResolved || receipt.Release.TaskID != "" {
				t.Fatalf("wrong cardless release: %+v", receipt)
			}
			break
		}
		if !strings.Contains(got.errOut, "claim_process_live") || time.Now().After(deadline) {
			t.Fatalf("release of cardless claim: %+v", got)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if replay := f.call(t, release[1:]...); replay.code != 0 || !strings.Contains(replay.out, string(interrupted.RunID)) {
		t.Fatalf("human release receipt: %+v", replay)
	}
	if next := successJSON[daemon.PhaseRunReceipt](t, f, append(runArgs, "--input", "{}")...); next.RunID == interrupted.RunID {
		t.Fatal("new invocation reused the interrupted run")
	}
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("restart stop: %+v", got)
	}
}

func TestPhaseRunCLIArguments(t *testing.T) {
	f := newCLIFixture(t)
	owner := strings.Repeat("a", 64)
	base := []string{"--json", "flow", "run", "--project-id", owner, "--phase", "intake", "--input"}
	for _, input := range []string{"", "[]", "{", `{"x":1,"x":2}`, `{"x":"` + strings.Repeat("z", 16<<10) + `"}`} {
		jsonError(t, f.call(t, append(base, input)...), 2, "invalid_arguments")
	}
	jsonError(t, f.call(t, append(base, "{}", "--task-id", "bad")...), 2, "invalid_arguments")
	jsonError(t, f.call(t, append(base, "{}")...), 3, "unavailable")
	if got := f.call(t, "flow", "release-claim", "--help"); got.code != 0 || !strings.Contains(got.out, "--confirm-live") {
		t.Fatalf("release claim help: %+v", got)
	}
	jsonError(t, f.call(t, "--json", "flow", "release-claim", "--project-id", owner, "--run-id", "invalid"), 2, "invalid_arguments")
	if got := f.call(t, "flow", "run", "--help"); got.code != 0 || !strings.Contains(got.out, "--input JSON") {
		t.Fatalf("phase run help: %+v", got)
	}
	if got := f.call(t, daemon.PhaseScriptHelper, "relative"); got.code != 2 {
		t.Fatalf("phase helper accepted non-daemon launch: %+v", got)
	}
	proc := f.command(t, daemon.PhaseScriptHelper, filepath.Join(f.root, "missing-snapshot"))
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	reader, writer, err := os.Pipe()
	sessionOK(t, err)
	defer reader.Close()
	defer writer.Close()
	proc.ExtraFiles = []*os.File{reader, reader, writer}
	if got := runCommand(t, proc); got.code != 1 {
		t.Fatalf("phase helper setup error: %+v", got)
	}
	if got := f.call(t, "flow", "run", "--phase", "intake", "--input", "{}", "--project-id", "bad"); got.code == 0 {
		t.Fatalf("bad project scope returned success: %+v", got)
	}
	if got := f.call(t, "--runtime-dir", "relative", "flow", "run", "--phase", "intake", "--input", "{}", "--project-id", owner); got.code == 0 {
		t.Fatalf("bad runtime directory returned success: %+v", got)
	}
	sessionOK(t, os.Mkdir(f.config, 0700))
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), "invalid")
	jsonError(t, f.call(t, append(base, "{}")...), 1, "configuration_error")
}

func TestPhaseScriptRepositoryTrustCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	stop := f.startDaemon(t, "daemon")
	cmd := f.command(t, append([]string{"--json", "init", "--no-service"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	owner := string(registered.Owner)
	path := filepath.Join(repo, "phase-runner")
	marker := filepath.Join(f.root, "trusted-invocations")
	write := func(generation string) {
		t.Helper()
		writeOnboardingFile(t, path, "#!/bin/sh\nprintf '%s\\n' "+generation+" >>"+quoteBuildFixtureArg(marker)+"\nexec sleep 120\n")
	}
	write("original")
	sessionOK(t, os.Mkdir(filepath.Join(repo, "inspect"), 0700))
	writeOnboardingFile(t, filepath.Join(repo, "inspect", "SKILL.md"), "---\nname: inspect\ndescription: Synthetic fixture\n---\nInspect input.\n")
	writeOnboardingFile(t, filepath.Join(repo, "shipit.flow.json"), `{"phases":[{"name":"intake","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"phase-runner","default":"on"}}],"done":"intake"}`)
	view := successJSON[tracking.FlowView](t, f, "flow", "validate", "--project-id", owner)
	if view.Repository == nil {
		t.Fatal("repository candidate missing")
	}
	successJSON[tracking.FlowView](t, f, "flow", "accept", "--project-id", owner, "--digest", view.Repository.Digest)
	successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "on", "--phase", "intake", "--project-id", owner)
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "fixture")
	snapshot := filepath.Join(f.data, "phase-scripts", owner, "intake", "script")
	until := func(label string, check func() bool) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for !check() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", label)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	read := func() string {
		out, _ := os.ReadFile(marker)
		return string(out)
	}
	until("first accepted script", func() bool { return read() == "original\n" })
	write("updated")
	until("old snapshot cleanup", func() bool {
		_, err := os.Stat(snapshot)
		return os.IsNotExist(err)
	})
	view = successJSON[tracking.FlowView](t, f, "flow", "show", "--project-id", owner)
	if view.AutopilotLabel("intake") != "paused" || view.Repository == nil || read() != "original\n" {
		t.Fatalf("repository change did not fence unreviewed script: %+v", view)
	}
	jsonError(t, f.call(t, "--json", "flow", "run", "--project-id", owner, "--phase", "intake", "--input", "{}"), 6, "conflict")
	successJSON[tracking.FlowView](t, f, "flow", "accept", "--project-id", owner, "--digest", view.Repository.Digest)
	until("newly accepted script", func() bool { return read() == "original\nupdated\n" })
	stop(syscall.SIGTERM)
}

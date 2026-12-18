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

func TestManualTriggersCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	bin := filepath.Join(f.root, "providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	harness := `#!/bin/sh
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write, danger-full-access]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
esac
cat >/dev/null
printf '%s\n' '{"type":"thread.started","thread_id":"0199a213-81c0-7800-8aa1-bbab2a035a65"}' '{"type":"turn.started"}' '{"type":"item.completed","item":{"id":"result","type":"agent_message","text":"done"}}' '{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}'
`
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(harness), 0700))
	stop := func() func(os.Signal) cliResult {
		daemon := f.command(t, "daemon")
		daemon.Env = append(daemon.Env, "PATH="+bin+":"+os.Getenv("PATH"))
		return startCLIDaemon(t, daemon, f.run)
	}()
	cmd := f.command(t, append([]string{"--json", "init", "--no-service"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	owner := string(registered.Owner)
	scripts := filepath.Join(f.root, "script starts")
	watches := filepath.Join(f.root, "watcher runs")
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "---\nname: inspect\ndescription: Synthetic fixture\n---\nInspect the card.\n")
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "discover"), []byte("#!/bin/sh\nprintf 'start\\n' >> "+quoteBuildFixtureArg(scripts)+"\nexec sleep 120\n"), 0700))
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "watch"), []byte("#!/bin/sh\nprintf '%s\\n' \"$1\" >> "+quoteBuildFixtureArg(watches)+"\n"), 0700))
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"test":{"phases":[`+
		`{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","retries":0}},`+
		`{"name":"scan","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"./discover","default":"on"}},`+
		`{"name":"check","watchers":[{"script":"./watch","args":["$task_id"],"interval":"1h"}]},`+
		`{"name":"done"}],"done":"done"}},"projects":{"`+owner+`":{"flow":"test","launch":{"codex":{"default":{"sandbox":"danger-full-access"}}}}}}`)
	successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "on", "--phase", "scan", "--project-id", owner)
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "fixture")
	waitLines := func(path string, want int) []string {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			data, _ := os.ReadFile(path)
			lines := strings.Fields(string(data))
			if len(lines) == want {
				return lines
			}
			if len(lines) > want || time.Now().After(deadline) {
				t.Fatalf("%s has %d lines, want %d: %q", path, len(lines), want, data)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}

	for _, args := range [][]string{{"flow", "trigger", "--help"}, {"flow", "script"}, {"flow", "script", "restart", "--help"}, {"flow", "watchers"}, {"flow", "watchers", "run", "--help"}} {
		if got := f.call(t, args...); got.code != 0 || !strings.Contains(got.out, "--phase NAME") {
			t.Fatalf("missing help for %v: %+v", args, got)
		}
	}
	for _, args := range [][]string{
		{"flow", "trigger", "--project-id", owner, "--phase", "intake"},
		{"flow", "trigger", "--project-id", owner, "--phase", "intake", "--task-id", "bad"},
		{"flow", "trigger", "--project-id", owner, "--phase", "bad/name", "--task-id", strings.Repeat("a", 32)},
		{"flow", "trigger", "--project-id", owner, "--phase", "intake", "--task-id", strings.Repeat("a", 32), "--actor", " "},
		{"flow", "script", "stop", "--project-id", owner, "--phase", "scan"},
		{"flow", "script", "restart", "--project-id", owner, "--phase", "scan", "extra"},
		{"flow", "watchers", "start", "--project-id", owner, "--phase", "check"},
		{"flow", "watchers", "run", "--project-id", owner, "--phase", "check", "--task-id", "bad"},
	} {
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 2, "invalid_arguments")
	}

	card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Manual card")
	trigger := []string{"--json", "flow", "trigger", "--project-id", owner, "--phase", "intake", "--task-id", string(card.ID)}
	jsonError(t, runConfirmedCommand(t, f.command(t, trigger...), "no\n"), 4, "confirmation_declined")
	leased := f.command(t, trigger...)
	leased.Env = append(leased.Env, daemon.FlowLeaseEnv+"=revoked-fixture")
	jsonError(t, runConfirmedCommand(t, leased), 4, "flow_credential_denied")
	jsonError(t, f.call(t, "--json", "flow", "trigger", "--project-id", owner, "--phase", "intake", "--task-id", strings.Repeat("f", 32)), 5, "not_found")
	receipt := successJSON[daemon.PhaseRunReceipt](t, f, trigger[1:]...)
	deadline := time.Now().Add(8 * time.Second)
	for {
		current := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(card.ID))
		if current.Status == tracking.StatusFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual run did not finish: %+v", current)
		}
		time.Sleep(25 * time.Millisecond)
	}
	jsonError(t, f.call(t, trigger...), 6, "conflict")
	status := successJSON[tracking.NativeStatus](t, f, "session", "status", "--project-id", owner, string(card.ID))
	details := status.CandidateDetails[receipt.RunID]
	if !details.Manual || details.Outcome != tracking.RunFailed || details.Attempt != 1 || details.Limit != 1 {
		t.Fatalf("session status lacks the manual run outcome: %+v", status)
	}
	if got := f.call(t, "session", "status", "--project-id", owner, string(card.ID)); got.code != 0 ||
		!strings.Contains(got.out, string(receipt.RunID)+" · run 1/1 · failed · manual\n    exited without a task report\n") {
		t.Fatalf("session status text: %+v", got)
	}

	waitLines(scripts, 1)
	jsonError(t, f.call(t, "--json", "flow", "script", "restart", "--project-id", owner, "--phase", "intake"), 4, "invalid_input")
	restarted := successJSON[daemon.ScriptRestartReceipt](t, f, "flow", "script", "restart", "--project-id", owner, "--phase", "scan", "--actor", "fixture")
	if restarted != (daemon.ScriptRestartReceipt{Phase: "scan", Stopped: true}) {
		t.Fatalf("restart receipt: %+v", restarted)
	}
	waitLines(scripts, 2)
	if got := f.call(t, "flow", "script", "restart", "--project-id", owner, "--phase", "scan"); got.code != 0 ||
		got.out != "Restarted the scan script; its running process was stopped first.\n" {
		t.Fatalf("restart text: %+v", got)
	}
	waitLines(scripts, 3)

	watched := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Watched card")
	successJSON[tracking.CardReceipt](t, f, "task", "move", "--project-id", owner, "--task-id", string(watched.ID),
		"--revision", fmt.Sprint(watched.Revision), "--phase", "check", "--status", "queued", "--actor", "fixture")
	waitLines(watches, 1)
	jsonError(t, f.call(t, "--json", "flow", "watchers", "run", "--project-id", owner, "--phase", "intake"), 4, "invalid_input")
	ran := successJSON[daemon.WatcherRunReceipt](t, f, "flow", "watchers", "run", "--project-id", owner, "--phase", "check", "--task-id", string(watched.ID))
	if ran != (daemon.WatcherRunReceipt{Started: 1}) {
		t.Fatalf("watcher run receipt: %+v", ran)
	}
	if got := waitLines(watches, 2); got[1] != string(watched.ID) {
		t.Fatalf("watcher ran for %v", got)
	}
	if got := f.call(t, "flow", "watchers", "run", "--project-id", owner, "--phase", "check"); got.code != 0 ||
		got.out != "Started 1 watcher run; 0 already running.\n" {
		t.Fatalf("watcher run text: %+v", got)
	}
	waitLines(watches, 3)
	// The daemon log records each trigger with its actor label.
	got := stop(syscall.SIGKILL)
	for _, want := range []string{
		`shipit: "cli" triggered a manual intake run on task ` + string(card.ID),
		`shipit: "fixture" restarted the scan script in project ` + owner,
		`shipit: "cli" ran check watchers in project ` + owner + " now: 1 started, 0 already running",
	} {
		if !strings.Contains(got.errOut, want) {
			t.Fatalf("daemon log misses %q: %s", want, got.errOut)
		}
	}
}

func TestSessionStatusShowsRunOutcomes(t *testing.T) {
	text := formatNativeStatus(tracking.NativeStatus{TaskID: "task", Candidates: []tracking.RunID{"run_a"}, Released: []tracking.RunID{"run_b", "run_c"},
		CandidateDetails: map[tracking.RunID]tracking.NativeCandidateDetails{
			"run_a": {Outcome: tracking.RunReported, Attempt: 2, Limit: 6},
			"run_b": {Outcome: tracking.RunTimedOut, Manual: true, Attempt: 6, Limit: 6, Reason: "harness timed out"},
			"run_c": {Adapter: "codex"},
		}})
	for _, want := range []string{
		"Selectable runs\n  run_a · run 2/6 · reported\n",
		"  run_b · run 6/6 · timed out · manual\n    harness timed out\n",
		"  run_c\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status text misses %q: %s", want, text)
		}
	}
}

func TestManualTriggerCLIRefusalsBeforeTheDaemon(t *testing.T) {
	f := newCLIFixture(t)
	owner := strings.Repeat("a", 64)
	commands := [][]string{
		{"flow", "trigger", "--phase", "intake", "--task-id", strings.Repeat("b", 32)},
		{"flow", "script", "restart", "--phase", "intake"},
		{"flow", "watchers", "run", "--phase", "check"},
	}
	for _, command := range commands {
		scoped := append(append([]string{"--json"}, command...), "--project-id", owner)
		jsonError(t, f.call(t, append([]string{"--runtime-dir", "relative"}, scoped...)...), 1, "unsafe_path")
		if got := f.call(t, append(append([]string{"--json"}, command...), "--repo", f.root)...); got.code == 0 {
			t.Fatalf("invalid worktree scope: %+v", got)
		}
	}
	for _, command := range commands[1:] {
		scoped := append(append([]string{"--json"}, command...), "--project-id", owner)
		jsonError(t, runConfirmedCommand(t, f.command(t, scoped...), "no\n"), 4, "confirmation_declined")
	}
	sessionOK(t, os.Mkdir(f.config, 0700))
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), "invalid")
	for _, command := range commands {
		jsonError(t, f.call(t, append(append([]string{"--json"}, command...), "--project-id", owner)...), 1, "configuration_error")
	}
	if got := formatScriptRestart(daemon.ScriptRestartReceipt{Phase: "scan"}); got != "Started the scan script; it was waiting out its crash backoff.\n" {
		t.Fatal(got)
	}
	if got := formatWatcherRun(daemon.WatcherRunReceipt{Started: 2, Running: 1}); got != "Started 2 watcher runs; 1 already running.\n" {
		t.Fatal(got)
	}
}

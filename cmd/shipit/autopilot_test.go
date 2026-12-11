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

	"github.com/contribyard/shipit/internal/tracking"
)

func TestAutopilotBoardTogglePersistsCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	stop := f.startDaemon(t, "daemon")
	cmd := f.command(t, append([]string{"--json", "init", "--no-service"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "Autopilot fixture")
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"test":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex"}},{"name":"done"}],"done":"done"}},"projects":{"`+string(registered.Owner)+`":{"flow":"test"}}}`)
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", string(registered.Owner), "--title", "Autopilot card")
	if task.Phase != "intake" {
		t.Fatalf("wrong initial phase: %+v", task)
	}
	inspect := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			got := f.call(t, "flow", "show", "--project-id", string(registered.Owner))
			if got.code == 0 && strings.Contains(got.out, "Autopilot intake: "+want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("autopilot state %s: %+v", want, got)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	inspect("off")
	board := f.command(t)
	board.Dir = repo
	expect, send, resize, wait := runOverviewTTY(t, board)
	resize(29, 120)
	expect("Autopilot card")
	expect("autopilot off")
	send("A")
	inspect("paused")
	send("\t")
	expect("intake · autopilot paused")
	send("A")
	inspect("off")
	// Bubble Tea repaints just the changed cells on this frame.
	expect("off ")
	send("A")
	inspect("paused")
	send("q")
	wait(0)
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop: %+v", got)
	}
	stop = f.startDaemon(t, "daemon")
	inspect("paused")
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop restarted daemon: %+v", got)
	}
}

func TestAutopilotHarnessReportsThroughCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	bin := filepath.Join(f.root, "synthetic-providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	receipt := filepath.Join(f.root, "skill receipt")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
esac
test "$1" = exec
test "$4" = -
test "$SHIPIT_BIN" = %s
test -n "$SHIPIT_FLOW_CREDENTIAL"
read -r task project revision run <<DATA
$(awk '/^\$inspect Shipit task/ {gsub(/[,).]/,""); print $4, $7, $11, $13}')
DATA
test -n "$run"
"$SHIPIT_BIN" --json task report --project-id "$project" --task-id "$task" --revision "$revision" --run-id "$run" --actor fixture --status complete --to-phase done --summary "Synthetic skill completed." >%s
printf '%%s\n' '{"type":"thread.started","thread_id":"00000000-0000-0000-0000-000000000001"}' '{"type":"turn.started"}' '{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":"Reported card progress."}}' '{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}'
`, quoteBuildFixtureArg(f.binary), quoteBuildFixtureArg(receipt))
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700))
	daemon := f.command(t, "daemon")
	daemon.Env = append(daemon.Env, "PATH="+bin+":"+os.Getenv("PATH"))
	stop := startCLIDaemon(t, daemon, f.run)
	cmd := f.command(t, append([]string{"--json", "init", "--no-service"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "---\nname: inspect\ndescription: Synthetic fixture\n---\nReport work through Shipit.\n")
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"test":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}},{"name":"done"}],"done":"done"}},"projects":{"`+string(registered.Owner)+`":{"flow":"test"}}}`)
	successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "on", "--phase", "intake", "--project-id", string(registered.Owner))
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", string(registered.Owner), "--title", "CLI skill card")
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", string(registered.Owner), "--revision", "0", "--actor", "fixture")
	deadline := time.Now().Add(8 * time.Second)
	for {
		current := successJSON[tracking.Task](t, f, "task", "get", "--project-id", string(registered.Owner), "--task-id", string(task.ID))
		if current.Phase == "done" && current.Status == tracking.StatusComplete {
			break
		}
		if current.Status == tracking.StatusFailed || time.Now().After(deadline) {
			data, _ := os.ReadFile(receipt)
			t.Fatalf("synthetic skill did not finish via CLI: %+v, receipt %q", current, data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	now := time.Now().UTC()
	metrics := successJSON[tracking.MetricsReport](t, f, "metrics", "--project-id", string(registered.Owner),
		"--from", now.Add(-time.Hour).Format(time.RFC3339Nano), "--to", now.Format(time.RFC3339Nano))
	if !metrics.CaughtUp || metrics.HistoricalMetrics != nil || len(metrics.Phases) != 2 || metrics.DonePhase != "done" ||
		metrics.Phases[0].Phase != "intake" || metrics.Phases[0].Throughput != 1 ||
		metrics.Phases[0].AutopilotRuns != 1 || metrics.Phases[0].AutopilotFailures != 0 || metrics.LeadTime.Samples != 1 {
		t.Fatalf("metrics did not use the configured flow and persisted skill run: %+v", metrics.MetricsValues)
	}
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop: %+v", got)
	}
	record, err := os.ReadFile(receipt)
	sessionOK(t, err)
	var reported tracking.CardReceipt
	sessionOK(t, json.Unmarshal(record, &reported))
	if reported.Audit.RunID == "" || reported.Audit.PreviousStatus != tracking.StatusRunning ||
		reported.Audit.PreviousPhase != "intake" || reported.Audit.Actor != "fixture" {
		t.Fatalf("missing audit linkage: %+v", reported)
	}
}

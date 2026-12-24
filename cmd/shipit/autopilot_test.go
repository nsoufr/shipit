package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestAutopilotBoardTogglePersistsCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	stop := f.startDaemon(t, "daemon")
	cmd := f.command(t, append([]string{"--json", "init"}, prepareOnboardingSkills(t, f)...)...)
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
	// Shift+A opens the phase menu; its toggle entry asks to confirm.
	toggle := func(label string) {
		t.Helper()
		send("A")
		expect(label)
		send("1")
		expect("confirm")
		send("y")
	}
	toggle("Turn autopilot on")
	inspect("paused")
	// Wait for the board to receive the new state before changing tabs.
	expect("paused")
	send("\tF")
	expect("intake · autopilot paused")
	// The retained label can appear during loading. The search count only
	// names intake once its cards are loaded. Leave search before opening the menu.
	expect("1 of 1 in intake")
	send("\r")
	toggle("Turn autopilot off")
	inspect("off")
	// Bubble Tea repaints just the changed cells on this frame.
	expect("off ")
	toggle("Turn autopilot on")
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
	evidenceDir := filepath.Join(f.root, "card evidence")
	sessionOK(t, os.Mkdir(evidenceDir, 0700))
	script := fmt.Sprintf(`#!/bin/sh
set -eu
evidence=%s
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
"resume --help")
    printf '%%s\n' 'Usage: codex resume [OPTIONS] [SESSION_ID] [PROMPT]' '  --cd <DIR> Working root' '  --no-daemon Embedded'
    exit ;;
esac
if [ "$1" = resume ]; then
    test "$#" = 7
    test "$2" = --no-daemon
    test "$3" = --cd
    test "$4" = "$(cat "$evidence/checkout")"
    test "$4" = "$(pwd -P)"
    test "$5" = -c
    test "$7" = 00000000-0000-0000-0000-000000000001
    test -z "${SHIPIT_FLOW_CREDENTIAL-}"
    test -t 0 && test -t 1 && test -t 2
    printf 'Resumed the autopilot session.\n'
    read -r line
    test "$line" = 'back to work'
    exit
fi
test -t 0 && test -t 1 && test -t 2
test -n "$TMUX_PANE"
for prompt do
    test "$prompt" != exec
    test "$prompt" != --json
done
test "$SHIPIT_BIN" = %s
test -n "$SHIPIT_FLOW_CREDENTIAL"
coverage=%s
if [ -n "$coverage" ]; then
    export GOCOVERDIR="$coverage"
fi
read -r task project revision run <<DATA
$(printf '%%s\n' "$prompt" | awk '/^\$inspect Shipit task/ {gsub(/[,).]/,""); print $4, $7, $11, $13}')
DATA
test -n "$run"
pwd -P >"$evidence/checkout"
printf '%%s' "$prompt" >"$evidence/prompt"
printf '%%s\n' "$run" >"$evidence/run.tmp"
mv "$evidence/run.tmp" "$evidence/run"
printf 'Interactive fixture ready\n'
while [ ! -f "$evidence/continue" ]; do sleep 0.02; done
read -r own_artifact other_task other_artifact own_comment other_comment <"$evidence/subjects"
export GORACE="${GORACE:-} atexit_sleep_ms=0"
read_evidence() {
    name=$1
    shift
    code=0
    "$SHIPIT_BIN" --json task "$@" --project-id "$project" >"$evidence/$name.out" 2>"$evidence/$name.err" || code=$?
    printf '%%s\n' "$code" >"$evidence/$name.code"
}
read_evidence own-artifact artifact get --task-id "$task" --artifact-id "$own_artifact" --version 1
read_evidence own-decision decision get --task-id "$task" --version 1
read_evidence own-artifact-list artifact list --task-id "$task"
read_evidence own-versions artifact versions --task-id "$task" --artifact-id "$own_artifact"
read_evidence own-export artifact export --stdout --task-id "$task" --artifact-id "$own_artifact" --version 1
read_evidence own-comments comment list --task-id "$task"
read_evidence own-comment comment get --task-id "$task" --comment-id "$own_comment"
read_evidence own-decisions decision list --task-id "$task"
read_evidence conflicting-export artifact export --stdout --output "$evidence/must-not-exist" --task-id "$task" --artifact-id "$own_artifact" --version 1
read_evidence repeated-stdout artifact export --stdout --stdout=false --output "$evidence/must-not-exist" --task-id "$task" --artifact-id "$own_artifact" --version 1
read_evidence false-stdout artifact export --stdout=false --output "$evidence/must-not-exist" --task-id "$task" --artifact-id "$own_artifact" --version 1
read_evidence other-artifact artifact get --task-id "$other_task" --artifact-id "$other_artifact" --version 1
read_evidence other-decision decision get --task-id "$other_task" --version 1
read_evidence other-artifact-list artifact list --task-id "$other_task"
read_evidence other-versions artifact versions --task-id "$other_task" --artifact-id "$other_artifact"
read_evidence other-export artifact export --stdout --task-id "$other_task" --artifact-id "$other_artifact" --version 1
read_evidence other-comments comment list --task-id "$other_task"
read_evidence other-comment comment get --task-id "$other_task" --comment-id "$other_comment"
read_evidence other-decisions decision list --task-id "$other_task"
pr=https://github.com/example/widgets/pull/42
read_evidence retitled-link update --task-id "$task" --revision "$revision" --pr-url "$pr" --title Retitled
read_evidence other-link update --task-id "$other_task" --revision 1 --pr-url "$pr"
read_evidence own-link update --task-id "$task" --revision "$revision" --pr-url "$pr"
read_evidence own-linked get --task-id "$task"
revision=$(sed -n 's/.*"revision":\([0-9]*\).*/\1/p' "$evidence/own-linked.out")
"$SHIPIT_BIN" --json task report --project-id "$project" --task-id "$task" --revision "$revision" --run-id "$run" --actor fixture --status complete --to-phase done --summary "Synthetic skill completed." >%s
exec sleep 45
`, quoteBuildFixtureArg(evidenceDir), quoteBuildFixtureArg(f.binary),
		quoteBuildFixtureArg(os.Getenv("SHIPIT_COVERAGE_DIR")), quoteBuildFixtureArg(receipt))
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700))
	start := func() func(os.Signal) cliResult {
		daemon := f.command(t, "daemon")
		daemon.Env = append(daemon.Env, "PATH="+bin+":"+os.Getenv("PATH"))
		return startCLIDaemon(t, daemon, f.run)
	}
	stop := start()
	cmd := f.command(t, append([]string{"--json", "init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "---\nname: inspect\ndescription: Synthetic fixture\n---\nReport work through Shipit.\n")
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"test":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}},{"name":"done"}],"done":"done"}},"projects":{"`+string(registered.Owner)+`":{"flow":"test"}}}`)
	successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "on", "--phase", "intake", "--project-id", string(registered.Owner))
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", string(registered.Owner), "--title", "CLI skill card")
	other := successJSON[tracking.Task](t, f, "task", "create", "--project-id", string(registered.Owner), "--title", "Other card")
	other = successJSON[tracking.CardReceipt](t, f, "task", "move", "--project-id", string(registered.Owner),
		"--task-id", string(other.ID), "--revision", fmt.Sprint(other.Revision), "--actor", "fixture", "--phase", "intake", "--status", "blocked").Task
	plan := filepath.Join(evidenceDir, "fixture plan")
	const planBytes = "Archived plan\n\x00\xff"
	sessionOK(t, os.WriteFile(plan, []byte(planBytes), 0600))
	attachPlan := func(card tracking.Task) tracking.ArtifactVersion {
		return successJSON[tracking.ArtifactVersion](t, f, "task", "artifact", "create", "--project-id", string(card.ProjectID),
			"--task-id", string(card.ID), "--title", card.Title, "--input", plan)
	}
	artifact, otherArtifact := attachPlan(task), attachPlan(other)
	addComment := func(card tracking.Task) tracking.Comment {
		return successJSON[tracking.Comment](t, f, "task", "comment", "add", "--project-id", string(card.ProjectID),
			"--task-id", string(card.ID), "--body", card.Title)
	}
	comment, otherComment := addComment(task), addComment(other)
	sessionOK(t, os.WriteFile(filepath.Join(evidenceDir, "subjects"),
		[]byte(fmt.Sprintf("%s %s %s %s %s\n", artifact.ID, other.ID, otherArtifact.ID, comment.ID, otherComment.ID)), 0600))

	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop for historical fixture: %+v", got)
	}
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	seedDecision := func(card tracking.Task, plan tracking.ArtifactVersion) tracking.HumanDecision {
		decision := tracking.HumanDecision{ProjectID: card.ProjectID, TaskID: card.ID, Version: 1, ReviewedRevision: card.Revision,
			Action: tracking.Release, Plan: tracking.PlanVersion{ArtifactID: plan.ID, Version: plan.Version},
			Actor: "fixture operator", RecordedAt: card.UpdatedAt}
		card.Revision++
		card.DecisionVersion = decision.Version
		card.Plan = decision.Plan
		taskRow, err := json.Marshal(card)
		sessionOK(t, err)
		decisionRow, err := json.Marshal(decision)
		sessionOK(t, err)
		sessionOK(t, db.Write([]store.Change{
			{Namespace: "tracking.tasks." + string(card.ProjectID), Key: string(card.ID), Value: taskRow},
			{Namespace: "tracking.decisions." + string(card.ProjectID) + "." + string(card.ID), Key: "0000000000000001", Value: decisionRow},
		}, []store.NewEvent{{Namespace: "historical-fixture"}}))
		return decision
	}
	decision := seedDecision(task, artifact)
	seedDecision(other, otherArtifact)
	sessionOK(t, db.Close())
	stop = start()
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", string(registered.Owner), "--revision", "0", "--actor", "fixture")
	deadline := time.Now().Add(8 * time.Second)
	var runID tracking.RunID
	for {
		run, err := os.ReadFile(filepath.Join(evidenceDir, "run"))
		if err == nil {
			runID = tracking.RunID(strings.TrimSpace(string(run)))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("harness never reached the active-run barrier: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	waitCLITask(t, f, registered.Owner, task.ID, tracking.StatusRunning, 8*time.Second)
	status := taskRuns(t, f, registered.Owner, task.ID)
	if len(status.Candidates) != 0 || status.CandidateDetails[runID].State != tracking.DaemonRunRunning {
		t.Fatalf("the daemon did not show the live run: %+v", status)
	}
	dir, err := os.ReadFile(filepath.Join(evidenceDir, "checkout"))
	sessionOK(t, err)
	prompt, err := os.ReadFile(filepath.Join(evidenceDir, "prompt"))
	sessionOK(t, err)
	const id = "00000000-0000-0000-0000-000000000001"
	writeManagedCodexTranscript(t, f, id, strings.TrimSpace(string(dir)), string(prompt))
	attach := func() (func(string), func(int)) {
		t.Helper()
		cmd := f.command(t)
		cmd.Dir = repo
		expect, send, resize, wait := runOverviewTTY(t, cmd)
		resize(36, 140)
		expect("CLI skill card")
		send("F")
		expect("2 of 2 in Overview")
		send(string(task.ID))
		expect("1 of 2 in Overview")
		send("\r")
		send("\r")
		expect("Comments")
		expect("[1]")
		send("1")
		expect("Interactive fixture ready")
		return send, wait
	}
	detach := func(send func(string), wait func(int)) {
		t.Helper()
		time.Sleep(500 * time.Millisecond)
		send("\x1b[1;2D")
		time.Sleep(100 * time.Millisecond)
		send("q")
		wait(0)
	}
	first, waitFirst := attach()
	second, waitSecond := attach()
	detach(first, waitFirst)
	detach(second, waitSecond)
	sessionOK(t, os.WriteFile(filepath.Join(evidenceDir, "continue"), nil, 0600))
	deadline = time.Now().Add(8 * time.Second)
	for {
		current := successJSON[tracking.Task](t, f, "task", "get", "--project-id", string(registered.Owner), "--task-id", string(task.ID))
		if current.Phase == "done" && current.Status == tracking.StatusComplete {
			if current.PRURL != "https://github.com/example/widgets/pull/42" || current.Title != task.Title {
				t.Fatalf("the run did not link its pull request: %+v", current)
			}
			break
		}
		if current.Status == tracking.StatusFailed || time.Now().After(deadline) {
			data, _ := os.ReadFile(receipt)
			t.Fatalf("synthetic skill did not finish via CLI: %+v, receipt %q", current, data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	deadline = time.Now().Add(8 * time.Second)
	for {
		status = taskRuns(t, f, registered.Owner, task.ID)
		if len(status.Candidates) == 1 && status.Candidates[0] == runID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("completed interactive session did not offer the same run to resume: %+v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The run left the autopilot's session, so Enter on its conversation
	// resumes it in one of its own.
	cmd = f.command(t)
	cmd.Dir = repo
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	resize(36, 140)
	expect("CLI skill card")
	send("F")
	expect("2 of 2 in Overview")
	send(string(task.ID))
	expect("1 of 2 in Overview")
	send("\r")
	send("\r")
	expect("Comments")
	send("v")
	expect("“inspect”")
	send("\r")
	expect("Autopilot run " + string(runID))
	send("\r")
	expect("Resumed the autopilot session.")
	send("back to work\r")
	expect("Codex session ended")
	send("q")
	wait(0)
	readResult := func(name string) cliResult {
		read := func(suffix string) string {
			data, err := os.ReadFile(filepath.Join(evidenceDir, name+suffix))
			sessionOK(t, err)
			return string(data)
		}
		var result cliResult
		_, err := fmt.Sscan(read(".code"), &result.code)
		sessionOK(t, err)
		result.out, result.errOut = read(".out"), read(".err")
		return result
	}
	t.Run("own artifact", func(t *testing.T) {
		got := readResult("own-artifact")
		var version tracking.ArtifactVersion
		if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &version) != nil || !reflect.DeepEqual(version, artifact) {
			t.Fatalf("credential did not return assigned artifact: %+v", got)
		}
	})
	t.Run("own decision", func(t *testing.T) {
		got := readResult("own-decision")
		var recorded tracking.HumanDecision
		if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &recorded) != nil || !reflect.DeepEqual(recorded, decision) {
			t.Fatalf("credential did not return assigned decision: %+v", got)
		}
	})
	for _, check := range []struct {
		name string
		got  any
		want any
	}{
		{"own-artifact-list", new(tracking.Page[tracking.ArtifactVersion]), &tracking.Page[tracking.ArtifactVersion]{Items: []tracking.ArtifactVersion{artifact}}},
		{"own-versions", new(tracking.Page[tracking.ArtifactVersion]), &tracking.Page[tracking.ArtifactVersion]{Items: []tracking.ArtifactVersion{artifact}}},
		{"own-comments", new(tracking.Page[tracking.Comment]), &tracking.Page[tracking.Comment]{Items: []tracking.Comment{comment}}},
		{"own-comment", new(tracking.Comment), &comment},
		{"own-decisions", new(tracking.Page[tracking.HumanDecision]), &tracking.Page[tracking.HumanDecision]{Items: []tracking.HumanDecision{decision}}},
	} {
		t.Run(check.name, func(t *testing.T) {
			got := readResult(check.name)
			if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), check.got) != nil || !reflect.DeepEqual(check.got, check.want) {
				t.Fatalf("wrong assigned evidence: %+v", got)
			}
		})
	}
	t.Run("own-export", func(t *testing.T) {
		if got := readResult("own-export"); got.code != 0 || got.errOut != "" || got.out != planBytes {
			t.Fatalf("stdout export = %#v, want exact artifact bytes", got)
		}
	})
	t.Run("own link", func(t *testing.T) {
		got := readResult("own-link")
		var linked tracking.Task
		if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &linked) != nil || linked.PRURL != "https://github.com/example/widgets/pull/42" {
			t.Fatalf("credential did not link the assigned card: %+v", got)
		}
	})
	for _, name := range []string{"conflicting-export", "repeated-stdout", "false-stdout"} {
		t.Run(name, func(t *testing.T) {
			jsonError(t, readResult(name), 2, "invalid_arguments")
			assertNoExport(t, evidenceDir, filepath.Join(evidenceDir, "must-not-exist"))
		})
	}
	for _, name := range []string{"other-artifact", "other-decision", "other-artifact-list", "other-versions",
		"other-export", "other-comments", "other-comment", "other-decisions", "retitled-link", "other-link"} {
		t.Run(name, func(t *testing.T) {
			jsonError(t, readResult(name), 4, "flow_credential_denied")
		})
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

func writeManagedCodexTranscript(t *testing.T, f cliFixture, id, dir, prompt string) {
	t.Helper()
	now := time.Now().UTC()
	rollouts := filepath.Join(f.root, "stores", "codex", "sessions", now.Format("2006/01/02"))
	sessionOK(t, os.MkdirAll(rollouts, 0700))
	transcript, err := os.Create(filepath.Join(rollouts, "rollout-"+id+".jsonl"))
	sessionOK(t, err)
	enc := json.NewEncoder(transcript)
	sessionOK(t, enc.Encode(map[string]any{"type": "session_meta", "timestamp": now, "payload": map[string]string{"id": id, "cwd": dir}}))
	sessionOK(t, enc.Encode(map[string]any{"type": "event_msg", "payload": map[string]string{"type": "user_message", "message": prompt}}))
	sessionOK(t, transcript.Close())
}

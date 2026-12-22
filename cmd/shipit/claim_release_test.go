package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

// Executable providers are synthetic, with a single generic phase slot.
func writeFixtureRunFlow(t *testing.T, f cliFixture, owner project.ID) {
	t.Helper()
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "SKILL.md"), []byte("---\nname: inspect\ndescription: Synthetic phase skill\n---\nReport the result through Shipit.\n"), 0600))
	settings := fmt.Sprintf(`{"version":1,"global_concurrency":1,"flows":{"fixture":{"phases":[{"name":"backlog","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, owner)
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), []byte(settings), 0600))
}

func claimReleaseCLIFixture(t *testing.T) (cliFixture, string, project.ID, tracking.Task, string, string, func(os.Signal) cliResult) {
	t.Helper()
	f := newCLIFixture(t)
	_, linked := prepareOnboardingRepo(t, f)
	identity, err := project.Discover(t.Context(), linked)
	sessionOK(t, err)
	sessionOK(t, os.Mkdir(f.data, 0700))
	sessionOK(t, os.Mkdir(f.config, 0700))
	writeFixtureRunFlow(t, f, identity.ID)
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "CLI claim release fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	sessionOK(t, db.Close())

	bin := filepath.Join(f.root, "synthetic-providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	marker, pidFile, batches := filepath.Join(f.root, "first-launch"), filepath.Join(f.root, "descendant-pid"), filepath.Join(f.root, "batches")
	script := `#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
"resume --help")
    printf '%s\n' 'Usage: codex resume [OPTIONS] [SESSION_ID]' '  --cd <DIR> Working root' '  --no-daemon Embedded'
    exit ;;
esac
test "$1" = --no-daemon
test -t 0
for prompt do :; done
read -r task project revision run <<DATA
$(printf '%s\n' "$prompt" | awk '/^\$inspect Shipit task/ {gsub(/[,).]/,""); print $4, $7, $11, $13}')
DATA
test -n "$run"
pwd -P >` + quoteBuildFixtureArg(filepath.Join(f.root, "launch-dir-")) + `"$task"
prompt_file=` + quoteBuildFixtureArg(filepath.Join(f.root, "launch-prompt-")) + `"$task"
printf '%s' "$prompt" >"$prompt_file.tmp"
mv "$prompt_file.tmp" "$prompt_file"
printf 'batch\n' >> ` + quoteBuildFixtureArg(batches) + `
while [ ! -e ` + quoteBuildFixtureArg(filepath.Join(f.root, "proceed")) + `-"$task" ]; do sleep 0.05; done
if [ ! -e ` + quoteBuildFixtureArg(marker) + ` ]; then
    : > ` + quoteBuildFixtureArg(marker) + `
    trap '' HUP
    sleep 300 </dev/null >/dev/null 2>&1 &
    printf '%s' "$!" > ` + quoteBuildFixtureArg(pidFile) + `
    exit 1
fi
exec ` + quoteBuildFixtureArg(f.binary) + ` --json task report --project-id "$project" --task-id "$task" --revision "$revision" --run-id "$run" --actor fixture --status waiting_for_user --summary "Second skill reported." >/dev/null
`
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700))
	sessionOK(t, os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 99\n"), 0700))
	cmd := f.command(t, "daemon")
	cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"))
	stop := startCLIDaemon(t, cmd, f.run)
	t.Cleanup(func() {
		if pid, err := readDescendant(pidFile); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	task := successJSON[tracking.Task](t, f, "task", "create", "--repo", linked, "--title", "Interrupted phase skill")
	_ = successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--repo", linked, "--revision", "0", "--actor", "fixture operator")
	waitCLITask(t, f, identity.ID, task.ID, tracking.StatusRunning, 10*time.Second)
	writeOnboardingFile(t, filepath.Join(f.root, "proceed-"+string(task.ID)), "")
	task = waitCLITask(t, f, identity.ID, task.ID, tracking.StatusFailed, 30*time.Second)
	return f, linked, identity.ID, task, pidFile, batches, stop
}

func readDescendant(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(data))
}

func waitCLITask(t *testing.T, f cliFixture, owner project.ID, id tracking.TaskID, want tracking.Status, limit time.Duration) tracking.Task {
	t.Helper()
	client := daemon.Client{RuntimeDir: f.run}
	deadline := time.Now().Add(limit)
	for {
		task, err := client.GetTask(t.Context(), owner, id)
		sessionOK(t, err)
		if task.Status == want {
			return task
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("task did not reach %s: %+v", want, task)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestClaimReleaseCLISmoke(t *testing.T) {
	f, linked, owner, task, pidFile, batches, stop := claimReleaseCLIFixture(t)
	defer stop(syscall.SIGTERM)
	scope := []string{"--repo", linked, "--task-id", string(task.ID)}
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--repo", linked)
	if len(inbox.Items) != 1 || inbox.Items[0].Kind != tracking.InboxInterruptedRun || inbox.Items[0].TaskID != task.ID {
		t.Fatalf("interruption inbox = %+v", inbox)
	}
	run := tracking.RunID(inbox.Items[0].Provenance.Reference)
	revision := strconv.FormatUint(task.Revision, 10)
	if task.Phase != tracking.PhaseBacklog || task.Revision != 3 || !run.Valid() {
		t.Fatalf("unexpected interrupted task: %+v", task)
	}
	reject := func(exit int, code string, args ...string) cliResult {
		t.Helper()
		got := f.call(t, append([]string{"--json"}, args...)...)
		jsonError(t, got, exit, code)
		return got
	}

	// Capacity stays held: another task in the project is not admitted.
	other := successJSON[tracking.Task](t, f, "task", "create", "--repo", linked, "--title", "Waiting for capacity")
	time.Sleep(time.Second)
	if waiting := successJSON[tracking.Task](t, f, "task", "get", "--repo", linked, "--task-id", string(other.ID)); waiting.Status != tracking.StatusQueued || waiting.Phase != tracking.PhaseBacklog {
		t.Fatalf("held claim admitted another task: %+v", waiting)
	}

	release := append([]string{"task", "decision", "release-claim", "--revision", revision, "--actor", "operator",
		"--run-id", string(run), "--note", "ps shows the leftover MCP server only"}, scope...)
	reject(2, "invalid_arguments", append([]string{"task", "decision", "release-claim", "--revision", revision, "--actor", "operator", "--run-id", string(run)}, scope...)...)
	reject(6, "claim_inbox_unresolved", release...)
	wrong := append([]string{"task", "decision", "release-claim", "--revision", revision, "--actor", "operator",
		"--run-id", "run_" + strings.Repeat("0", 32), "--note", "wrong run"}, scope...)
	reject(6, "claim_run_mismatch", wrong...)
	release = append(release, "--resolve-inbox")
	pid, err := readDescendant(pidFile)
	sessionOK(t, err)
	live := reject(6, "claim_process_live", release...)
	if !strings.Contains(live.errOut, "pid "+strconv.Itoa(pid)) || !strings.Contains(live.errOut, "sleep") {
		t.Fatalf("live refusal did not list the descendant %d: %s", pid, live.errOut)
	}

	// After the operator stops the leftover process, the automatic check passes.
	sessionOK(t, syscall.Kill(pid, syscall.SIGKILL))
	var released cliResult
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		released = f.call(t, release...)
		if released.code == 0 || !time.Now().Before(deadline) {
			break
		}
	}
	if released.code != 0 || !strings.Contains(released.out, "Status: failed") || !strings.Contains(released.out, "Process check: clear") ||
		!strings.Contains(released.out, "Resolved inbox entry") || !strings.Contains(released.out, "workspace is retained") {
		t.Fatalf("release-claim failed: %+v", released)
	}
	replayed := successJSON[daemon.ClaimReleaseReceipt](t, f, release...)
	if replayed.Task.Revision != 4 || replayed.Release.TaskRevision != 4 || replayed.Release.ReviewedRevision != 3 ||
		!replayed.Release.InboxResolved || replayed.Release.ProcessCheck.Outcome != tracking.ProcessCheckClear {
		t.Fatalf("unexpected replay: %+v", replayed)
	}
	stale := append([]string{"task", "decision", "release-claim", "--revision", "4", "--actor", "operator",
		"--run-id", string(run), "--note", "ps shows the leftover MCP server only"}, scope...)
	reject(6, "claim_release_recorded", stale...)

	// The freed slot admits the waiting task, and shaping continues on the parent.
	waitCLITask(t, f, owner, other.ID, tracking.StatusRunning, 30*time.Second)
	promptPath := filepath.Join(f.root, "launch-prompt-"+string(other.ID))
	var prompt []byte
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		prompt, err = os.ReadFile(promptPath)
		if err == nil || time.Now().After(deadline) {
			sessionOK(t, err)
			break
		}
	}
	dir, err := os.ReadFile(filepath.Join(f.root, "launch-dir-"+string(other.ID)))
	sessionOK(t, err)
	writeManagedCodexTranscript(t, f, cliNativeUUID, strings.TrimSpace(string(dir)), string(prompt))
	writeOnboardingFile(t, filepath.Join(f.root, "proceed-"+string(other.ID)), "")
	admitted := waitCLITask(t, f, owner, other.ID, tracking.StatusWaitingForUser, 30*time.Second)
	if admitted.Phase != tracking.PhaseBacklog {
		t.Fatalf("freed capacity did not admit the waiting task: %+v", admitted)
	}
	launches, err := os.ReadFile(batches)
	sessionOK(t, err)
	if string(launches) != "batch\nbatch\n" {
		t.Fatalf("unexpected launches: %q", launches)
	}
	waitCLIStoppedCandidate(t, f, owner, other.ID)
}

func waitCLIStoppedCandidate(t *testing.T, f cliFixture, owner project.ID, id tracking.TaskID) {
	t.Helper()
	client := daemon.Client{RuntimeDir: f.run}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		status, err := client.NativeStatus(t.Context(), owner, id)
		sessionOK(t, err)
		if len(status.Candidates) == 1 && !status.MoreCandidates {
			details := status.CandidateDetails[status.Candidates[0]]
			if details.Outcome == tracking.RunReported && details.State == "" {
				return
			}
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the reported run did not end: %+v", status)
		}
	}
}

func TestClaimReleaseProblems(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{tracking.ErrClaimRunMismatch, "claim_run_mismatch"},
		{tracking.ErrDecisionRevision, "decision_revision"},
		{tracking.ErrClaimReleaseRecorded, "claim_release_recorded"},
		{tracking.ErrClaimInboxUnresolved, "claim_inbox_unresolved"},
	} {
		if got := diagnose(tc.err); got.Code != tc.code || got.exit != 6 {
			t.Fatalf("%v diagnosed as %+v", tc.err, got)
		}
	}
	if got := diagnose(tracking.ErrClaimNotHeld); got.Code != "claim_not_held" || got.exit != 4 {
		t.Fatalf("absent claim diagnosed as %+v", got)
	}
	live := liveProcessProblem(tracking.ProcessCheck{Outcome: tracking.ProcessCheckLive, Directory: "/data/workspaces/run",
		Processes: []tracking.LiveProcess{{PID: 7, Command: "node server"}}})
	if live.Code != "claim_process_live" || live.exit != 6 || !strings.Contains(live.Message, `pid 7 ("node server")`) {
		t.Fatalf("unexpected live problem: %+v", live)
	}
	text := humanResult(daemon.ClaimReleaseReceipt{Release: tracking.ClaimRelease{
		ClaimID: "claim", RunID: "run", Actor: "operator", Note: "checked", InboxID: "entry", InboxResolved: true, ConfirmedLive: true,
		ProcessCheck: tracking.ProcessCheck{Outcome: tracking.ProcessCheckLive, Directory: "/data/workspaces/run",
			Processes: []tracking.LiveProcess{{PID: 9, Command: "sleep 300"}}},
	}})
	for _, want := range []string{"Claim claim released for run run", `pid 9 ("sleep 300")`, "Resolved inbox entry entry", "workspace is retained"} {
		if !strings.Contains(text, want) {
			t.Fatalf("human receipt is missing %q: %s", want, text)
		}
	}
}

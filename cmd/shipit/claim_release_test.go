package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// The first synthetic investigation leaves a descendant in its process group
// and workspace, like a stdio MCP server that outlives Codex, so the daemon
// publishes it as interrupted with its claim held. Later launches are normal.
func claimReleaseCLIFixture(t *testing.T) (cliFixture, string, project.ID, tracking.Task, string, string, func(os.Signal) cliResult) {
	t.Helper()
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	output, err := exec.CommandContext(t.Context(), "git", "-C", repo, "rev-parse", "HEAD").Output()
	sessionOK(t, err)
	commit := strings.TrimSpace(string(output))
	identity, err := project.Discover(t.Context(), linked)
	sessionOK(t, err)
	sessionOK(t, os.Mkdir(f.data, 0700))
	sessionOK(t, os.Mkdir(f.config, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), []byte(`{"version":1,"global_concurrency":1,"roles":{"investigate":{"harness":"codex","model":"cli-fixture"}}}`), 0600))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "CLI claim release fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	task, err := local.CreateTask(identity.ID, tracking.NewTask{Title: "Interrupted investigation", OriginalReport: "Original report"})
	sessionOK(t, err)
	sessionOK(t, db.Close())

	bin := filepath.Join(f.root, "synthetic-providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	marker, pidFile, batches := filepath.Join(f.root, "first-launch"), filepath.Join(f.root, "descendant-pid"), filepath.Join(f.root, "batches")
	report, err := json.Marshal(fmt.Sprintf(`{"revision":%q,"observations":["Synthetic"],"commands":[],"hypotheses":[],"gaps":[],"questions":[]}`, commit))
	sessionOK(t, err)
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
test "$1" = exec
/bin/cat >/dev/null
printf 'batch\n' >> '` + batches + `'
if [ ! -e '` + marker + `' ]; then
    : > '` + marker + `'
    sleep 300 </dev/null >/dev/null 2>&1 &
    printf '%s' "$!" > '` + pidFile + `'
fi
/bin/cat <<'JSONL'
{"type":"thread.started","thread_id":"` + cliNativeUUID + `"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":` + string(report) + `}}
{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}
JSONL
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
	_ = successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--repo", linked, "--revision", "0", "--actor", "fixture operator")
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
	run := task.InvestigationFailure
	revision := strconv.FormatUint(task.Revision, 10)
	if task.Phase != tracking.PhaseShaping || task.Revision != 4 || run == "" {
		t.Fatalf("unexpected interrupted task: %+v", task)
	}
	reject := func(exit int, code string, args ...string) cliResult {
		t.Helper()
		got := f.call(t, append([]string{"--json"}, args...)...)
		jsonError(t, got, exit, code)
		return got
	}

	// Plan v2 is appended while the claim is held, without a task revision.
	plan := uploadHandoffPlan(t, f, scope, "Shared plan v1")
	path := filepath.Join(t.TempDir(), "plan.md")
	sessionOK(t, os.WriteFile(path, []byte("Shared plan v2"), 0600))
	planV2 := successJSON[tracking.ArtifactVersion](t, f, append([]string{"task", "artifact", "append", "--artifact-id", string(plan.ID),
		"--title", "Reviewed plan", "--input", path, "--source", "human", "--author", "Human reviewer"}, scope...)...)
	split := func(child tracking.TaskID, revision string) []string {
		return append([]string{"task", "split", "--revision", revision, "--child-id", string(child), "--title", "Child " + string(child[:4]),
			"--scope", "Child scope", "--actor", "Human planner", "--plan-artifact-id", string(plan.ID), "--plan-version", strconv.FormatUint(planV2.Version, 10)}, scope...)
	}
	first, second := tracking.TaskID("2015d267f5b84377b48369c9c623f994"), tracking.TaskID("81b17ee9fb1d4c508e2c6fe1e4eda1f4")

	// Each refused operation names the held claim, its run and the release command.
	for _, args := range [][]string{
		append([]string{"task", "decision", "return-to-shaping", "--revision", revision, "--actor", "operator"}, scope...),
		append([]string{"task", "decision", "release", "--revision", revision, "--actor", "operator", "--plan-artifact-id", string(plan.ID), "--plan-version", "2"}, scope...),
		append([]string{"task", "decision", "repair", "--revision", revision, "--actor", "operator"}, scope...),
		split(first, revision),
	} {
		got := reject(6, "investigation_unconfirmed", args...)
		if !strings.Contains(got.errOut, string(run)) || !strings.Contains(got.errOut, "release-claim") {
			t.Fatalf("refusal did not cite the held claim: %s", got.errOut)
		}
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
	if released.code != 0 || !strings.Contains(released.out, "Status: waiting_for_user") || !strings.Contains(released.out, "Process check: clear") ||
		!strings.Contains(released.out, "Resolved inbox entry") || !strings.Contains(released.out, "workspace is retained") {
		t.Fatalf("release-claim failed: %+v", released)
	}
	replayed := successJSON[daemon.ClaimReleaseReceipt](t, f, release...)
	if replayed.Task.Revision != 5 || replayed.Release.TaskRevision != 5 || replayed.Release.ReviewedRevision != 4 ||
		!replayed.Release.InboxResolved || replayed.Release.ProcessCheck.Outcome != tracking.ProcessCheckClear {
		t.Fatalf("unexpected replay: %+v", replayed)
	}
	stale := append([]string{"task", "decision", "release-claim", "--revision", "5", "--actor", "operator",
		"--run-id", string(run), "--note", "ps shows the leftover MCP server only"}, scope...)
	reject(6, "claim_release_recorded", stale...)

	// The freed slot admits the waiting task, and shaping continues on the parent.
	admitted := waitCLITask(t, f, owner, other.ID, tracking.StatusWaitingForUser, 30*time.Second)
	if admitted.Phase != tracking.PhaseShaping {
		t.Fatalf("freed capacity did not admit the waiting task: %+v", admitted)
	}
	launches, err := os.ReadFile(batches)
	sessionOK(t, err)
	if string(launches) != "batch\nbatch\n" {
		t.Fatalf("unexpected launches: %q", launches)
	}
	for _, child := range []tracking.TaskID{first, second} {
		receipt := successJSON[tracking.SplitReceipt](t, f, split(child, "5")...)
		if receipt.ParentID != task.ID || receipt.Task.Status != tracking.StatusWaitingForUser {
			t.Fatalf("unexpected split: %+v", receipt)
		}
	}
	_ = successJSON[daemon.RelationshipChange](t, f, "task", "relationship", "add-dependency", "--repo", linked,
		"--task-id", string(second), "--prerequisite-id", string(first))
	parent := successJSON[tracking.Task](t, f, "task", "get", "--repo", linked, "--task-id", string(task.ID))
	if parent.Revision != 5 || parent.Status != tracking.StatusWaitingForUser || parent.InvestigationFailure != "" {
		t.Fatalf("unexpected parent after splitting: %+v", parent)
	}
}

func TestClaimReleaseProblems(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{tracking.ErrClaimRunMismatch, "claim_run_mismatch"},
		{tracking.ErrClaimInboxUnresolved, "claim_inbox_unresolved"},
		{tracking.ErrInvestigationUnconfirmed, "investigation_unconfirmed"},
	} {
		if got := diagnose(tc.err); got.Code != tc.code || got.exit != 6 {
			t.Fatalf("%v diagnosed as %+v", tc.err, got)
		}
	}
	live := liveProcessProblem(tracking.ProcessCheck{Outcome: tracking.ProcessCheckLive, Directory: "/data/workspaces/run",
		Processes: []tracking.LiveProcess{{PID: 7, Command: "node server"}}})
	if live.Code != "claim_process_live" || live.exit != 6 || !strings.Contains(live.Message, `pid 7 ("node server")`) {
		t.Fatalf("unexpected live problem: %+v", live)
	}
	client := daemon.Client{RuntimeDir: filepath.Join(t.TempDir(), "missing")}
	held := errors.Join(tracking.ErrConflict, tracking.ErrInvestigationUnconfirmed)
	if err := heldClaimProblem(t.Context(), client, project.ID(strings.Repeat("1", 64)), tracking.TaskID(strings.Repeat("a", 32)), held); err != held {
		t.Fatalf("unreadable task changed the refusal: %v", err)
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

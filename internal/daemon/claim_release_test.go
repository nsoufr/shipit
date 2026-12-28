package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// interruptedDaemonRun recovers a flow run with no stop receipt while retaining
// its claim and its owned worktree.
func interruptedDaemonRun(t *testing.T, f *resourceFixture, title string) (tracking.Run, tracking.Task, string) {
	t.Helper()
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	concurrency := 2
	view := tracking.FlowView{ProjectID: f.owner, Name: "fixture", Source: "user",
		Definition: flow.Definition{Phases: []flow.Phase{
			{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"},
				Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on", Concurrency: &concurrency}},
			{Name: "done"},
		}, Done: "done"}}
	view, err = f.local.ObserveAutopilots(t.Context(), view, "", 0)
	resourceOK(t, err)
	task, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: title})
	resourceOK(t, err)
	claim, _, err := f.local.SelectAutopilot(view, "intake")
	resourceOK(t, err)
	run, err := f.local.BindRun(f.owner, claim.ID, claim.Revision)
	resourceOK(t, err)
	owned, err := f.resources.acquireSource(t.Context(), identity, run.ID, f.commit, nil)
	resourceOK(t, err)
	_, granted, err := f.local.RecordHarnessLaunch(f.owner, run.ID, run.Revision, 2, "codex", nil)
	resourceOK(t, err)
	if granted == (tracking.HarnessLaunch{}) {
		t.Fatal("fixture failed to grant launch")
	}
	resourceOK(t, f.local.RecoverInterruptedExecutions(t.Context()))
	task, err = f.local.GetTask(f.owner, run.TaskID)
	resourceOK(t, err)
	if task.Phase != "intake" || task.Status != tracking.StatusFailed {
		t.Fatalf("run did not fail in place after interruption: %+v", task)
	}
	return run, task, owned.Worktree
}

func TestClaimReleaseOverSocketChecksTheWorkspace(t *testing.T) {
	f := newResourceFixture(t)
	run, task, worktree := interruptedDaemonRun(t, f, "Interrupted run")
	client := serveFixture(t, f, Config{})
	ctx := t.Context()

	input := tracking.ClaimReleaseInput{RunID: run.ID, Actor: "operator", Note: "The Codex MCP servers exited."}
	_, err := client.ReleaseInterruptedClaim(ctx, f.owner, task.ID, task.Revision, input)
	resourceError(t, err, tracking.ErrClaimInboxUnresolved)
	wrong := input
	other, _, _ := interruptedDaemonRun(t, f, "Other interrupted run")
	wrong.RunID = other.ID
	_, err = client.ReleaseInterruptedClaim(ctx, f.owner, task.ID, task.Revision, wrong)
	resourceError(t, err, tracking.ErrClaimRunMismatch)

	// A descendant left in the run's worktree is reported, never signaled.
	sleeper := exec.CommandContext(ctx, "sleep", "60")
	sleeper.Dir = worktree
	resourceOK(t, sleeper.Start())
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })
	input.ResolveInbox = true
	refused, err := client.ReleaseInterruptedClaim(ctx, f.owner, task.ID, task.Revision, input)
	resourceError(t, err, tracking.ErrClaimProcessLive)
	if refused.Refused == nil || !slices.ContainsFunc(refused.Refused.Processes, func(p tracking.LiveProcess) bool {
		return p.PID == sleeper.Process.Pid && strings.Contains(p.Command, "sleep")
	}) {
		t.Fatalf("live process was not reported: %+v", refused)
	}
	_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, task.ID)
	resourceOK(t, err)
	resourceOK(t, sleeper.Process.Kill())
	_ = sleeper.Wait()

	receipt, err := client.ReleaseInterruptedClaim(ctx, f.owner, task.ID, task.Revision, input)
	resourceOK(t, err)
	if receipt.Task.Status != task.Status || receipt.Task.Phase != task.Phase || receipt.Task.Revision != task.Revision+1 ||
		receipt.Release.ProcessCheck.Outcome != tracking.ProcessCheckClear || !receipt.Release.InboxResolved ||
		!strings.HasPrefix(worktree, receipt.Release.ProcessCheck.Directory+"/") {
		t.Fatalf("unexpected release receipt: %+v", receipt)
	}
	_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, task.ID)
	resourceError(t, err, tracking.ErrNotFound)
	_, err = os.Stat(filepath.Join(worktree, "payload"))
	resourceOK(t, err)
	replayed, err := client.ReleaseInterruptedClaim(ctx, f.owner, task.ID, task.Revision, input)
	resourceOK(t, err)
	if replayed.Release.RecordedAt != receipt.Release.RecordedAt || replayed.Task.Revision != receipt.Task.Revision {
		t.Fatalf("replay differs: %+v", replayed)
	}
	_, err = client.ReleaseInterruptedClaim(ctx, f.owner, task.ID, receipt.Task.Revision, input)
	resourceError(t, err, tracking.ErrConflict)
	_, err = client.ReleaseInterruptedClaim(ctx, f.owner, task.ID, task.Revision, tracking.ClaimReleaseInput{RunID: run.ID, Actor: "operator"})
	resourceError(t, err, tracking.ErrInvalid)

	// Startup recovery accepts the released run.
	resourceOK(t, f.local.RecoverInterruptedExecutions(t.Context()))
}

func TestClaimReleaseRecordsAnUnavailableCheck(t *testing.T) {
	f := newResourceFixture(t)
	run, task, _ := interruptedDaemonRun(t, f, "Interrupted run")
	original := workspaceProcesses
	t.Cleanup(func() { workspaceProcesses = original })
	workspaceProcesses = func(string) ([]tracking.LiveProcess, error) { return nil, errors.New("no process table") }
	receipt, err := releaseClaim(f.local, claimReleaseParams{taskRevisionParams{taskScope{projectScope{f.owner}, task.ID}, task.Revision},
		tracking.ClaimReleaseInput{RunID: run.ID, Actor: "operator", Note: "Checked with ps.", ResolveInbox: true}})
	resourceOK(t, err)
	if receipt.Release.ProcessCheck.Outcome != tracking.ProcessCheckUnavailable {
		t.Fatalf("unexpected check: %+v", receipt.Release)
	}
}

func TestWorkspaceProcessScanners(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "workspaces", "run")
	proc := filepath.Join(root, "proc")
	for name, cwd := range map[string]string{"101": dir + "/checkout", "102": root, "103": dir, "self": dir, "0": dir} {
		resourceOK(t, os.MkdirAll(filepath.Join(proc, name), 0700))
		resourceOK(t, os.Symlink(cwd, filepath.Join(proc, name, "cwd")))
	}
	resourceOK(t, os.MkdirAll(filepath.Join(proc, "104"), 0700))
	resourceOK(t, os.WriteFile(filepath.Join(proc, "101", "cmdline"), []byte("node\x00mcp-server\x00"), 0600))
	found, err := procWorkspaceProcesses(proc, dir)
	resourceOK(t, err)
	if !slices.Equal(found, []tracking.LiveProcess{{PID: 101, Command: "node mcp-server"}, {PID: 103}}) {
		t.Fatalf("unexpected /proc scan: %+v", found)
	}
	_, err = procWorkspaceProcesses(filepath.Join(root, "missing"), dir)
	resourceError(t, err, os.ErrNotExist)

	output := "p201\ncnode\nfcwd\nn" + dir + "\np202\nczsh\nfcwd\nn" + root + "\n\np203\nn" + dir + "-sibling\npbad\nn" + dir + "\n"
	found, err = lsofWorkspaceProcesses(dir, func() ([]byte, error) { return []byte(output), nil }, func() map[int]string { return nil })
	resourceOK(t, err)
	if !slices.Equal(found, []tracking.LiveProcess{{PID: 201, Command: "node"}}) {
		t.Fatalf("unexpected lsof scan: %+v", found)
	}
	// Without a process in the directory, no command lines are looked up.
	found, err = lsofWorkspaceProcesses(dir, func() ([]byte, error) { return []byte("p202\nczsh\nfcwd\nn" + root + "\n"), nil },
		func() map[int]string { t.Error("command lines were read for an empty directory"); return nil })
	resourceOK(t, err)
	if len(found) != 0 {
		t.Fatalf("a process outside the directory was found: %+v", found)
	}
	_, err = lsofWorkspaceProcesses(dir, func() ([]byte, error) { return nil, exec.ErrNotFound }, nil)
	resourceError(t, err, exec.ErrNotFound)

	// Both platform selections run against this host without a fixture.
	_, err = scanWorkspaceProcesses("linux", dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	_, _ = scanWorkspaceProcesses("darwin", root)

	// The list is whole, without this process. What a check shows is bounded.
	var many []tracking.LiveProcess
	for pid := 1; pid <= tracking.MaxLiveProcesses+1; pid++ {
		many = appendLiveProcess(many, pid+os.Getpid(), " "+strings.Repeat("é", 300)+" ")
	}
	many = appendLiveProcess(many, os.Getpid(), "self")
	if len(many) != tracking.MaxLiveProcesses+1 || many[0].Command != strings.Repeat("é", 300) {
		t.Fatalf("process list is not whole: %d %q", len(many), many[0].Command)
	}
	shown := boundedProcesses(many)
	if len(shown) != tracking.MaxLiveProcesses || len(shown[0].Command) > 512 || !strings.HasPrefix(shown[0].Command, "é") ||
		!(tracking.ProcessCheck{Outcome: tracking.ProcessCheckLive, Directory: dir, Processes: shown}).Valid() {
		t.Fatalf("shown processes were not bounded: %d %q", len(shown), shown[0].Command)
	}
	if !withinDirectory(dir, dir) || withinDirectory(dir+"-sibling", dir) || !withinDirectory(dir+"/"+strconv.Itoa(1), dir) {
		t.Fatal("directory containment is wrong")
	}
}

func TestClaimReleaseErrorsPropagateOnWire(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code errorCode
	}{
		{tracking.ErrClaimRunMismatch, codeClaimRunMismatch},
		{tracking.ErrDecisionRevision, "decision_revision"},
		{tracking.ErrClaimReleaseRecorded, "claim_release_recorded"},
		{tracking.ErrClaimInboxUnresolved, codeClaimInboxUnresolved},
	} {
		t.Run(string(tc.code), func(t *testing.T) {
			value, code := resultOrError(ClaimReleaseReceipt{}, tc.err)
			if value != nil || code != tc.code {
				t.Fatalf("refusal returned %#v, %q", value, code)
			}
			client, finish := trackingReplyPeer(t, decisionReleaseClaim, []byte("{\"version\":1,\"error\":\""+string(tc.code)+"\"}\n"))
			task := tracking.TaskID(strings.Repeat("b", 32))
			_, err := client.ReleaseInterruptedClaim(t.Context(), projectOne, task, 4,
				tracking.ClaimReleaseInput{RunID: tracking.RunID("run_" + strings.Repeat("1", 32)), Actor: "operator", Note: "gone"})
			finish()
			if !errors.Is(err, tc.err) || !errors.Is(err, tracking.ErrConflict) || errors.Is(err, ErrUncertainWrite) {
				t.Fatalf("client returned %v", err)
			}
		})
	}
	_, err := Client{}.ReleaseInterruptedClaim(t.Context(), projectOne, tracking.TaskID(strings.Repeat("b", 32)), 0, tracking.ClaimReleaseInput{})
	resourceError(t, err, tracking.ErrInvalid)
}

func TestCorrectionFlowReleaseRejectsCardScopedSubject(t *testing.T) {
	f := newResourceFixture(t)
	for _, request := range []request{
		{Method: phaseReleaseClaim, Params: []byte(`{"project_id":"` + string(f.owner) + `","task_id":"` + strings.Repeat("a", 32) + `"}`)},
		{Method: decisionReleaseClaim, Params: []byte(`{"project_id":"` + string(f.owner) + `"}`)},
	} {
		if _, code := dispatchTracking(t.Context(), f.local, request); code != codeInvalidInput {
			t.Fatalf("wrong subject accepted via %s: %s", request.Method, code)
		}
	}
}

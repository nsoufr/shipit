package daemon

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// finishedRun acquires a real workspace, launches the run and records a
// completion without releasing the workspace.
func (f *resourceFixture) finishedRun(t *testing.T, title string, outcome tracking.HarnessOutcome) (tracking.Run, OwnedResources) {
	t.Helper()
	run := f.run(t, title)
	owned, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	bundle, err := f.local.GetRunResources(f.owner, run.ID)
	resourceOK(t, err)
	run, launch, err := f.local.RecordHarnessLaunch(f.owner, run.ID, run.Revision, bundle.Revision, "synthetic", nil)
	resourceOK(t, err)
	if outcome == "" {
		return run, owned
	}
	exit := 1
	_, err = f.local.FinishHarnessExecution(launch, tracking.HarnessCompletion{Outcome: outcome, ExitCode: &exit,
		Stdout: tracking.HarnessOutput{Unavailable: true}, Stderr: tracking.HarnessOutput{Unavailable: true}})
	resourceOK(t, err)
	return run, owned
}

func (f *resourceFixture) expectWorkspaceState(t *testing.T, id tracking.RunID, want tracking.ResourceState) {
	t.Helper()
	state, err := f.resources.Get(f.owner, id)
	resourceOK(t, err)
	if state.State != want {
		t.Fatalf("workspace of %s is %s, want %s: %+v", id, state.State, want, state)
	}
}

func TestWorkspaceSweepReleasesOnlyFinishedRuns(t *testing.T) {
	f := newResourceFixture(t)
	finished, owned := f.finishedRun(t, "finished without release", tracking.HarnessExitFailed)
	uncertain, _ := f.finishedRun(t, "uncertain stop", tracking.HarnessUncertain)
	running, _ := f.finishedRun(t, "still running", "")
	prepared := f.run(t, "acquired, launch pending")
	_, err := f.resources.Acquire(t.Context(), f.owner, prepared.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	other := project.ID(strings.Repeat("b", 64))
	_, err = f.local.CreateProject(other, tracking.ProjectDraft{Name: "second project"})
	resourceOK(t, err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	sweepWorkspaces(canceled, f.resources, 1)
	f.expectWorkspaceState(t, finished.ID, tracking.ResourcesReady)

	sweepWorkspaces(t.Context(), f.resources, 1)
	f.expectWorkspaceState(t, finished.ID, tracking.ResourcesReleased)
	if _, err := os.Lstat(owned.Directory); !os.IsNotExist(err) {
		t.Fatalf("workspace directory remains: %v", err)
	}
	if output := fixtureGit(t, f.repo, "worktree", "list", "--porcelain"); strings.Contains(output, owned.Worktree) {
		t.Fatalf("released checkout still registered: %s", output)
	}
	for _, id := range []tracking.RunID{uncertain.ID, running.ID, prepared.ID} {
		f.expectWorkspaceState(t, id, tracking.ResourcesReady)
	}
}

func TestWorkspaceSweepKeepsTheCurrentCardContinuation(t *testing.T) {
	f, _, card, batch := autopilotRetentionFixture(t, time.Second)
	output := fmt.Sprintf(`{"type":"result","status":"success","continuation":{"session_id":%q}}`, codexFixtureThread) + "\n"
	first, old := batch(output, false)
	sweepWorkspaces(t.Context(), f.resources, tracking.MaxPageSize)
	f.expectWorkspaceState(t, first.ID, tracking.ResourcesReady)
	_, err := os.Stat(old.Worktree)
	resourceOK(t, err)

	second, current := batch(output, false)
	sweepWorkspaces(t.Context(), f.resources, tracking.MaxPageSize)
	f.expectWorkspaceState(t, first.ID, tracking.ResourcesReleased)
	_, err = os.Stat(old.Worktree)
	resourceError(t, err, os.ErrNotExist)
	f.expectWorkspaceState(t, second.ID, tracking.ResourcesReady)
	_, err = os.Stat(current.Worktree)
	resourceOK(t, err)
	status, err := f.local.GetNativeStatus(f.owner, card.ID)
	resourceOK(t, err)
	if !slices.Equal(status.Candidates, []tracking.RunID{second.ID}) || !slices.Contains(status.Released, first.ID) {
		t.Fatalf("sweep did not leave only the current continuation selectable: %+v", status)
	}
}

func TestWorkspaceSweepStopsOnARejectedProjectPage(t *testing.T) {
	f := newResourceFixture(t)
	finished, _ := f.finishedRun(t, "finished without release", tracking.HarnessExitFailed)
	sweepWorkspaces(t.Context(), f.resources, tracking.MaxPageSize+1)
	f.expectWorkspaceState(t, finished.ID, tracking.ResourcesReady)
}

func TestWorkspaceLoopReleasesWithoutAClient(t *testing.T) {
	f := newResourceFixture(t)
	finished, _ := f.finishedRun(t, "released by the loop", tracking.HarnessExitFailed)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		loopWorkspaces(ctx, f.resources, time.Millisecond)
	}()
	defer func() { cancel(); <-done }()
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		state, err := f.resources.Get(f.owner, finished.ID)
		resourceOK(t, err)
		if state.State == tracking.ResourcesReleased {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("finished workspace was not released by the loop")
		case <-tick.C:
		}
	}
}

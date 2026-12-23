package daemon

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// finishedRun acquires a real workspace, launches the run and records a
// completion that released capacity without releasing the workspace.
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

func TestWorkspaceSweepReleasesOnlyFinishedRuns(t *testing.T) {
	f := newResourceFixture(t)
	finished, owned := f.finishedRun(t, "finished without release", tracking.HarnessExitFailed)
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
	state, err := f.resources.Get(f.owner, finished.ID)
	resourceOK(t, err)
	if state.State != tracking.ResourcesReady {
		t.Fatalf("canceled sweep changed the workspace: %+v", state)
	}

	sweepWorkspaces(t.Context(), f.resources, 1)
	state, err = f.resources.Get(f.owner, finished.ID)
	resourceOK(t, err)
	if state.State != tracking.ResourcesReleased {
		t.Fatalf("finished run kept its workspace: %+v", state)
	}
	if _, err := os.Lstat(owned.Directory); !os.IsNotExist(err) {
		t.Fatalf("workspace directory remains: %v", err)
	}
	if output := fixtureGit(t, f.repo, "worktree", "list", "--porcelain"); strings.Contains(output, owned.Worktree) {
		t.Fatalf("released checkout still registered: %s", output)
	}
	for _, id := range []tracking.RunID{running.ID, prepared.ID} {
		state, err := f.resources.Get(f.owner, id)
		resourceOK(t, err)
		if state.State != tracking.ResourcesReady {
			t.Fatalf("sweep touched a live workspace %s: %+v", id, state)
		}
	}
}

func TestWorkspaceSweepToleratesUnreadableProjects(t *testing.T) {
	f := newResourceFixture(t)
	sweepWorkspaces(t.Context(), f.resources, tracking.MaxPageSize+1)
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

package daemon

import (
	"os"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestSplitResultKeepsExactIntentAndReportsCurrentParent(t *testing.T) {
	ctx := t.Context()
	input := tracking.SplitInput{ChildID: workflowTaskID, Scope: "One implementation unit",
		SplitOrigin: tracking.SplitOrigin{ParentID: parentTaskID, ParentRevision: 4,
			SharedPlan: workflowPlan, Title: "Original title", Actor: "Human planner"}}
	_, err := (Client{}).SplitTask(ctx, "invalid", input)
	wantError(t, err, tracking.ErrInvalid)
	task := tracking.Task{ID: input.ChildID, ProjectID: projectOne, Title: input.Title, OriginalReport: input.Scope,
		Description: input.Scope, Priority: tracking.P4, Revision: 1, Phase: tracking.PhaseShaping, Status: tracking.StatusWaitingForUser,
		CreatedAt: workflowTime, UpdatedAt: workflowTime, Split: input.SplitOrigin}
	receipt := tracking.SplitReceipt{Task: task, ParentID: input.ParentID}
	call := func(c Client) (tracking.SplitReceipt, error) { return c.SplitTask(ctx, projectOne, input) }
	workflowReply(t, taskSplit, receipt, true, true, call)
	receipt.ParentID = otherTaskID
	receipt.Task.Revision++
	receipt.Task.Title = "Edited later"
	workflowReply(t, taskSplit, receipt, true, true, call)
	receipt.ParentID = input.ChildID
	workflowReply(t, taskSplit, receipt, false, true, call)
	receipt.ParentID = ""
	receipt.Task.Split.SharedPlan.Version++
	workflowReply(t, taskSplit, receipt, false, true, call)

	stopped := task
	stopped.Stopped, stopped.Status, stopped.DecisionVersion = true, tracking.StatusBlocked, 1
	stopped.Title, stopped.Revision = "Edited after stopping", 2
	workflowReply(t, taskSplit, tracking.SplitReceipt{Task: stopped}, false, true, call)
	stopped.Revision++
	workflowReply(t, taskSplit, tracking.SplitReceipt{Task: stopped}, true, true, call)

	retried := task
	retried.LastInvestigationRetry = tracking.RunID("run_" + string(otherTaskID))
	retried.Phase, retried.Status, retried.Plan = tracking.PhaseBuild, tracking.StatusQueued, workflowPlan
	retried.DecisionVersion, retried.BuildDecisionVersion, retried.Revision = 1, 1, 2
	workflowReply(t, taskSplit, tracking.SplitReceipt{Task: retried}, false, true, call)
	// One release, two returns (one for the failed investigation), then the
	// second release. The graph must include the investigation retry edge.
	retried.DecisionVersion, retried.BuildDecisionVersion, retried.Revision = 4, 4, 7
	workflowReply(t, taskSplit, tracking.SplitReceipt{Task: retried}, false, true, call)
	retried.Revision++
	workflowReply(t, taskSplit, tracking.SplitReceipt{Task: retried}, true, true, call)
}

func TestReleaseRepositoryRequiresBoundCanonicalSource(t *testing.T) {
	f := newResourceFixture(t)
	input := tracking.DecisionInput{Action: tracking.Release, Actor: "Reviewer", Plan: workflowPlan,
		Review: tracking.ReleaseReview{SourceCommit: f.commit, GraphRevision: (tracking.TaskRelationships{}).ReviewRevision(f.owner, workflowTaskID, 0)}}
	_, err := verifiedReleaseRepository(t.Context(), f.local, f.owner, input)
	wantError(t, err, tracking.ErrNotFound)
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	want, err := f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	bound, err := verifiedReleaseRepository(t.Context(), f.local, f.owner, input)
	resourceOK(t, err)
	if bound != want {
		t.Fatalf("verified source %v does not match bound source %v", bound, want)
	}
	resourceOK(t, os.Rename(f.repo, f.repo+"-moved"))
	_, err = verifiedReleaseRepository(t.Context(), f.local, f.owner, input)
	wantError(t, err, tracking.ErrNotFound)
}

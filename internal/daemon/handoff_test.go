package daemon

import (
	"testing"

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
		Description: input.Scope, Priority: tracking.P4, Revision: 1, Phase: "custom", Status: tracking.StatusQueued, FlowCard: true,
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

}

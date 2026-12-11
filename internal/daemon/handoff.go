package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const taskSplit = "task.split"

type splitParams struct {
	projectScope
	tracking.SplitInput
}

func (c Client) SplitTask(ctx context.Context, owner project.ID, input tracking.SplitInput) (tracking.SplitReceipt, error) {
	if !owner.Valid() || !input.Valid() {
		return tracking.SplitReceipt{}, tracking.ErrInvalid
	}
	scope := taskScope{projectScope{owner}, input.ChildID}
	return callTracking(ctx, c, taskSplit, splitParams{scope.projectScope, input}, func(receipt tracking.SplitReceipt) bool {
		task := receipt.Task
		return scope.matches(task) && task.Split == input.SplitOrigin && task.OriginalReport == input.Scope &&
			(receipt.ParentID == "" || receipt.ParentID.Valid() && receipt.ParentID != task.ID)
	}, true)
}

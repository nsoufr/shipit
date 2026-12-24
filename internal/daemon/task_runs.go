package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	taskRuns            = "task.runs"
	maxTaskRunsResponse = 64 << 10
)

// TaskRuns reports the runs of a task and which of their conversations a
// person can open.
func (c Client) TaskRuns(ctx context.Context, owner project.ID, task tracking.TaskID) (tracking.TaskRuns, error) {
	p := taskScope{projectScope{owner}, task}
	if !p.valid() {
		return tracking.TaskRuns{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, taskRuns, p, func(s tracking.TaskRuns) bool {
		return s.Valid() && s.ProjectID == owner && s.TaskID == task
	}, false)
}

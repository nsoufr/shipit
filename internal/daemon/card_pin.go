package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// cardPinSet sets the operator's pin of a task's board cards. Flow
// credentials are not granted it.
const cardPinSet = "task.pin.set"

type cardPinParams struct {
	taskScope
	Pinned bool `json:"pinned"`
}

// SetCardPin pins or unpins a task's board cards. It sets a state rather
// than toggling one, so retrying an uncertain write is safe.
func (c Client) SetCardPin(ctx context.Context, owner project.ID, task tracking.TaskID, pinned bool) (tracking.CardPin, error) {
	scope := taskScope{projectScope{owner}, task}
	if !scope.valid() {
		return tracking.CardPin{}, tracking.ErrInvalid
	}
	want := tracking.CardPin{ProjectID: owner, TaskID: task, Pinned: pinned}
	return callTracking(ctx, c, cardPinSet, cardPinParams{scope, pinned}, func(got tracking.CardPin) bool {
		return got == want
	}, true)
}

func dispatchCardPin(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	return track(ctx, req.Params, func(p cardPinParams) (tracking.CardPin, error) {
		return local.SetCardPin(ctx, p.ProjectID, p.TaskID, p.Pinned)
	})
}

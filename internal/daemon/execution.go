package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	projectExecutionGet    = "project.execution.get"
	projectExecutionEnable = "project.execution.enable"
	projectExecutionPause  = "project.execution.pause"
)

type projectExecutionParams struct {
	ProjectID *project.ID `json:"project_id"`
	Revision  *uint64     `json:"revision,omitempty"`
	Actor     *string     `json:"actor,omitempty"`
}

func isProjectExecutionMethod(method string) bool {
	return method == projectExecutionGet || method == projectExecutionEnable || method == projectExecutionPause
}

func dispatchProjectExecution(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	var params projectExecutionParams
	if !decodeParams(req.Params, &params) || params.ProjectID == nil {
		return nil, codeInvalidRequest
	}
	mutates := req.Method != projectExecutionGet
	switch {
	case mutates && (params.Revision == nil || params.Actor == nil),
		!mutates && (params.Revision != nil || params.Actor != nil):
		return nil, codeInvalidRequest
	case ctx.Err() != nil:
		return nil, codeInternal
	}
	owner := *params.ProjectID
	switch req.Method {
	case projectExecutionGet:
		return resultOrError(local.GetProjectExecution(owner))
	case projectExecutionEnable:
		return resultOrError(local.EnableProjectExecution(owner, *params.Revision, *params.Actor))
	default: // projectExecutionPause
		return resultOrError(local.PauseProjectExecution(owner, *params.Revision, *params.Actor))
	}
}

func decodeExecutionControlResult(data []byte, control *tracking.ExecutionControl) error {
	result, err := tracking.DecodeExecutionControl(data)
	if err != nil {
		return ErrProtocol
	}
	*control = result
	return nil
}

// GetProjectExecution reads local execution control, independently of the tracking vendor.
func (c Client) GetProjectExecution(ctx context.Context, owner project.ID) (tracking.ExecutionControl, error) {
	if !owner.Valid() {
		return tracking.ExecutionControl{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, projectExecutionGet, projectScope{owner}, func(control tracking.ExecutionControl) bool {
		return control.ProjectID == owner
	}, false)
}

// EnableProjectExecution permits future admissions at the expected revision.
func (c Client) EnableProjectExecution(ctx context.Context, owner project.ID, revision uint64, actor string) (tracking.ExecutionControl, error) {
	return c.setProjectExecution(ctx, projectExecutionEnable, owner, revision, actor, tracking.ExecutionEnabled)
}

// PauseProjectExecution prevents future admissions at the expected revision.
func (c Client) PauseProjectExecution(ctx context.Context, owner project.ID, revision uint64, actor string) (tracking.ExecutionControl, error) {
	return c.setProjectExecution(ctx, projectExecutionPause, owner, revision, actor, tracking.ExecutionPaused)
}

func (c Client) setProjectExecution(ctx context.Context, method string, owner project.ID, revision uint64, actor string, state tracking.ExecutionState) (tracking.ExecutionControl, error) {
	if !owner.Valid() || !tracking.ValidInboxActor(actor) {
		return tracking.ExecutionControl{}, tracking.ErrInvalid
	}
	params := projectExecutionParams{&owner, &revision, &actor}
	return callTracking(ctx, c, method, params, func(control tracking.ExecutionControl) bool {
		if control.ProjectID != owner || control.State != state {
			return false
		}
		// Same-state replays preserve the actor of the previous effective change.
		return control.Revision == revision ||
			(control.Revision > revision && control.Revision-revision == 1 && control.Actor == actor)
	}, true)
}

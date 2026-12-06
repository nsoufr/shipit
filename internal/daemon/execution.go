package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func (Client) GetProjectExecution(context.Context, project.ID) (tracking.ExecutionControl, error) {
	return tracking.ExecutionControl{}, ErrUnknownMethod
}

func (Client) EnableProjectExecution(context.Context, project.ID, uint64, string) (tracking.ExecutionControl, error) {
	return tracking.ExecutionControl{}, ErrUnknownMethod
}

func (Client) PauseProjectExecution(context.Context, project.ID, uint64, string) (tracking.ExecutionControl, error) {
	return tracking.ExecutionControl{}, ErrUnknownMethod
}

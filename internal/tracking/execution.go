package tracking

import (
	"time"

	"github.com/contribyard/shipit/internal/project"
)

const executionNamespace = "project.execution"

type ExecutionState string

const (
	ExecutionPaused  ExecutionState = "paused"
	ExecutionEnabled ExecutionState = "enabled"
)

type ExecutionControl struct {
	ProjectID project.ID     `json:"project_id"`
	State     ExecutionState `json:"state"`
	Revision  uint64         `json:"revision"`
	Actor     string         `json:"actor,omitempty"`
	UpdatedAt time.Time      `json:"updated_at,omitzero"`
}

func (*Local) GetProjectExecution(project.ID) (ExecutionControl, error) {
	return ExecutionControl{}, ErrInvalid
}

func (*Local) EnableProjectExecution(project.ID, uint64, string) (ExecutionControl, error) {
	return ExecutionControl{}, ErrInvalid
}

func (*Local) PauseProjectExecution(project.ID, uint64, string) (ExecutionControl, error) {
	return ExecutionControl{}, ErrInvalid
}

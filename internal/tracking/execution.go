package tracking

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const executionNamespace = "project.execution"

// ExecutionState is the project's permission for future work admission.
type ExecutionState string

const (
	ExecutionPaused  ExecutionState = "paused"
	ExecutionEnabled ExecutionState = "enabled"
)

// ExecutionControl records the current state and the last effective change.
// Revision zero is the implicit paused state and carries no audit metadata.
type ExecutionControl struct {
	ProjectID project.ID     `json:"project_id"`
	State     ExecutionState `json:"state"`
	Revision  uint64         `json:"revision"`
	Actor     string         `json:"actor,omitempty"`
	UpdatedAt time.Time      `json:"updated_at,omitzero"`
}

// GetProjectExecution reads the project's control without recording a change.
func (l *Local) GetProjectExecution(owner project.ID) (ExecutionControl, error) {
	control, _, err := readProjectExecution(l.db, owner)
	return control, err
}

// EnableProjectExecution permits future admissions at the expected revision.
func (l *Local) EnableProjectExecution(owner project.ID, revision uint64, actor string) (ExecutionControl, error) {
	return l.setProjectExecution(owner, revision, actor, ExecutionEnabled)
}

// PauseProjectExecution prevents future admissions at the expected revision.
func (l *Local) PauseProjectExecution(owner project.ID, revision uint64, actor string) (ExecutionControl, error) {
	return l.setProjectExecution(owner, revision, actor, ExecutionPaused)
}

func (l *Local) setProjectExecution(owner project.ID, revision uint64, actor string, state ExecutionState) (ExecutionControl, error) {
	if !ValidInboxActor(actor) {
		return ExecutionControl{}, ErrInvalid
	}
	control, conditions, err := readProjectExecution(l.db, owner)
	if err != nil {
		return ExecutionControl{}, err
	}
	if control.Revision != revision {
		return ExecutionControl{}, ErrConflict
	}
	if control.State == state {
		return control, nil
	}
	if revision == math.MaxUint64 {
		return ExecutionControl{}, ErrConflict
	}
	at := l.now().UTC()
	if !validInboxTime(at) {
		return ExecutionControl{}, ErrInvalid
	}
	if at.Before(control.UpdatedAt) {
		at = control.UpdatedAt
	}
	control.State, control.Revision, control.Actor, control.UpdatedAt = state, revision+1, actor, at
	data, err := json.Marshal(control)
	if err != nil {
		return ExecutionControl{}, ErrInvalid
	}
	err = l.db.WriteIf(conditions,
		[]store.Change{{Namespace: executionNamespace, Key: string(owner), Value: data}},
		[]store.NewEvent{{Namespace: executionNamespace, Data: data}},
	)
	if errors.Is(err, store.ErrConflict) {
		return ExecutionControl{}, ErrConflict
	}
	if err != nil {
		return ExecutionControl{}, err
	}
	return control, nil
}

func readProjectExecution(db recordGetter, owner project.ID) (ExecutionControl, []store.Condition, error) {
	_, projectRow, err := readProject(db, owner)
	if err != nil {
		return ExecutionControl{}, nil, err
	}
	control, controlRow, err := read(db, executionNamespace, string(owner), decodeStoredExecution)
	switch {
	case errors.Is(err, ErrNotFound):
		control = ExecutionControl{ProjectID: owner, State: ExecutionPaused}
	case err != nil:
		return ExecutionControl{}, nil, err
	}
	return control, []store.Condition{
		{Namespace: projectNamespace, Key: string(owner), Expected: projectRow},
		{Namespace: executionNamespace, Key: string(owner), Expected: controlRow},
	}, nil
}

func decodeStoredExecution(_ string, key string, value []byte) (ExecutionControl, error) {
	control, err := DecodeExecutionControl(value)
	if err != nil || string(control.ProjectID) != key || control.Revision == 0 {
		return ExecutionControl{}, store.ErrCorrupt
	}
	return control, nil
}

// DecodeExecutionControl validates the shared wire and storage schema. A
// materialized record additionally requires a positive revision and key match.
func DecodeExecutionControl(value []byte) (ExecutionControl, error) {
	var record struct {
		ProjectID project.ID     `json:"project_id"`
		State     ExecutionState `json:"state"`
		Revision  *uint64        `json:"revision"`
		Actor     jsontext.Value `json:"actor"`
		UpdatedAt jsontext.Value `json:"updated_at"`
	}
	if json.Unmarshal(value, &record, json.RejectUnknownMembers(true)) != nil ||
		!record.ProjectID.Valid() || record.Revision == nil {
		return ExecutionControl{}, store.ErrCorrupt
	}
	control := ExecutionControl{ProjectID: record.ProjectID, State: record.State, Revision: *record.Revision}
	// Each effective change toggles the state from the paused default.
	state := ExecutionPaused
	if control.Revision%2 == 1 {
		state = ExecutionEnabled
	}
	if control.State != state {
		return ExecutionControl{}, store.ErrCorrupt
	}
	if control.Revision == 0 {
		if record.Actor != nil || record.UpdatedAt != nil {
			return ExecutionControl{}, store.ErrCorrupt
		}
	} else if json.Unmarshal(record.Actor, &control.Actor) != nil || !ValidInboxActor(control.Actor) ||
		!decodeExecutionTime(record.UpdatedAt, &control.UpdatedAt) {
		return ExecutionControl{}, store.ErrCorrupt
	}
	return control, nil
}

func decodeExecutionTime(value []byte, at *time.Time) bool {
	var text string
	return json.Unmarshal(value, &text) == nil && strings.HasSuffix(text, "Z") &&
		unmarshalInboxTime(value, at) == nil && validInboxTime(*at)
}

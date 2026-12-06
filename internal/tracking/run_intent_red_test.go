package tracking

import (
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/project"
)

// Test-only placeholders let the unimplemented contract fail behaviorally
// while the existing packages and smoke targets still compile in RED.
var errRunIntentMissing = errors.New("missing durable execution run API")

type RunID string

func (id RunID) Valid() bool { return len(id) == 36 && id[:4] == "run_" && validID(string(id[4:])) }

type RunState string

const (
	RunPrepared       RunState = "prepared"
	RunLaunchIntended RunState = "launch_intended"
)

type Run struct {
	ID                   RunID       `json:"id"`
	ProjectID            project.ID  `json:"project_id"`
	ClaimID              ClaimID     `json:"claim_id"`
	TaskID               TaskID      `json:"task_id"`
	TaskRevision         uint64      `json:"task_revision"`
	Phase                Phase       `json:"phase"`
	Plan                 PlanVersion `json:"plan"`
	PR                   PRRevision  `json:"pr"`
	DecisionVersion      uint64      `json:"decision_version"`
	BuildDecisionVersion uint64      `json:"build_decision_version"`
	Revision             uint64      `json:"revision"`
	State                RunState    `json:"state"`
	CreatedAt            time.Time   `json:"created_at"`
	LaunchIntentAt       time.Time   `json:"launch_intent_at,omitzero"`
}

func (*Local) BindRun(project.ID, ClaimID, uint64) (Run, error) {
	return Run{}, errRunIntentMissing
}

func (*Local) RecordLaunchIntent(project.ID, RunID, uint64, DependencyProofReader) (Run, bool, error) {
	return Run{}, false, errRunIntentMissing
}

func (*Local) GetRun(project.ID, RunID) (Run, error) {
	return Run{}, errRunIntentMissing
}

func (*Local) RunForClaim(project.ID, ClaimID) (Run, error) {
	return Run{}, errRunIntentMissing
}

func (*Local) ListRuns(project.ID, PageRequest) (Page[Run], error) {
	return Page[Run]{}, errRunIntentMissing
}

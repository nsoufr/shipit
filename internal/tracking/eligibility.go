package tracking

import (
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

type EligibilityReason string

const (
	EligibilityReady             EligibilityReason = "ready"
	EligibilityProjectPaused     EligibilityReason = "project_paused"
	EligibilityTaskStopped       EligibilityReason = "task_stopped"
	EligibilityNotQueued         EligibilityReason = "not_queued"
	EligibilityUnsupportedPhase  EligibilityReason = "unsupported_phase"
	EligibilityReserved          EligibilityReason = "reserved"
	EligibilityAggregate         EligibilityReason = "aggregate"
	EligibilityBuildUnauthorized EligibilityReason = "build_unauthorized"
	EligibilityPlanSuperseded    EligibilityReason = "plan_superseded"
	EligibilityDependencyUnknown EligibilityReason = "dependency_unknown"
)

type EligibilitySnapshot struct {
	Task           Task
	Reason         EligibilityReason
	PrerequisiteID TaskID
	conditions     []store.Condition
}

func (s EligibilitySnapshot) Eligible() bool { return s.Reason == EligibilityReady }

type DependencyProof struct {
	ProjectID      project.ID
	PrerequisiteID TaskID
}

type DependencyProofReader func(owner project.ID, prerequisite TaskID, get func(namespace, key string) ([]byte, error)) (DependencyProof, error)

type ExecutionEligibility struct {
	local  *Local
	proofs DependencyProofReader
}

func (l *Local) Eligibility(proofs DependencyProofReader) *ExecutionEligibility {
	return &ExecutionEligibility{local: l, proofs: proofs}
}

func (e *ExecutionEligibility) InspectTask(owner project.ID, task TaskID) (EligibilitySnapshot, error) {
	return EligibilitySnapshot{}, store.ErrInvalid
}

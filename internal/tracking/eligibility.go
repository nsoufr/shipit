package tracking

import (
	"bytes"
	"errors"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// EligibilityReason describes the first applicable execution gate.
type EligibilityReason string

const (
	EligibilityReady             EligibilityReason = "ready"
	EligibilityProjectPaused     EligibilityReason = "project_paused"
	EligibilityTaskStopped       EligibilityReason = "task_stopped"
	EligibilityTodoistPlacement  EligibilityReason = "todoist_placement_unreconciled"
	EligibilityNotQueued         EligibilityReason = "not_queued"
	EligibilityUnsupportedPhase  EligibilityReason = "unsupported_phase"
	EligibilityReserved          EligibilityReason = "reserved"
	EligibilityAggregate         EligibilityReason = "aggregate"
	EligibilityBuildUnauthorized EligibilityReason = "build_unauthorized"
	EligibilityPlanSuperseded    EligibilityReason = "plan_superseded"
	EligibilityGraphSuperseded   EligibilityReason = "graph_superseded"
	EligibilityDependencyUnknown EligibilityReason = "dependency_unknown"
)

// EligibilitySnapshot describes the inspected task at one point in time.
// Admission must inspect again inside its own snapshot and fence the observed
// records in its write transaction. A returned snapshot grants no authority.
type EligibilitySnapshot struct {
	Task   Task
	Reason EligibilityReason
	// PrerequisiteID is the first prerequisite whose delivery is unknown.
	PrerequisiteID TaskID
	conditions     []store.Condition
	qaSpecialized  QASpecializedKind
}

func (s EligibilitySnapshot) Eligible() bool { return s.Reason == EligibilityReady }

// DependencyProof is the subject whose delivery a trusted reader verified.
// The zero value indicates unknown delivery.
type DependencyProof struct {
	ProjectID      project.ID
	PrerequisiteID TaskID
}

// DependencyProofReader verifies persisted delivery evidence for exactly the
// requested prerequisite. It is trusted runtime code. Use get synchronously
// during the call for all evidence reads, including any missing records that
// affect the result. It reads the same snapshot as eligibility, and its
// observations are fenced independently of adapter-owned values. The reader
// must not retain get, consult external state, or perform mutations.
type DependencyProofReader func(owner project.ID, prerequisite TaskID, get func(namespace, key string) ([]byte, error)) (DependencyProof, error)

// ExecutionEligibility inspects local execution gates with trusted proof plumbing.
type ExecutionEligibility struct {
	local  *Local
	proofs DependencyProofReader
}

// Eligibility configures read-only inspection. With no trusted proof reader,
// prerequisites remain unknown until a delivery receipt adapter is available.
func (l *Local) Eligibility(proofs DependencyProofReader) *ExecutionEligibility {
	return &ExecutionEligibility{local: l, proofs: proofs}
}

// InspectTask reads the requested task and its execution gates in one snapshot.
func (e *ExecutionEligibility) InspectTask(owner project.ID, id TaskID) (EligibilitySnapshot, error) {
	if !owner.Valid() || !id.Valid() {
		return EligibilitySnapshot{}, ErrInvalid
	}
	var snapshot EligibilitySnapshot
	err := e.local.db.ReadRecords(func(view store.RecordView) error {
		control, conditions, err := readProjectExecution(view, owner)
		if err != nil {
			return err
		}
		task, rawTask, err := readStoredTask(view, owner, id, decodeReservationTask)
		if err != nil {
			return err
		}
		graph, rawGraph, err := readTaskGraph(view, owner)
		if err != nil {
			return err
		}
		conditions = append(conditions, store.Condition{Namespace: relationshipNamespace, Key: string(owner), Expected: rawGraph})
		snapshot, _, err = e.inspect(view, control, graph, task, rawTask, conditions, false)
		return err
	})
	return snapshot, err
}

// inspect checks task-specific eligibility within the caller's coherent view.
func (e *ExecutionEligibility) inspect(view store.RecordView, control ExecutionControl, graph taskGraph, task Task, rawTask []byte, shared []store.Condition, correctness bool) (EligibilitySnapshot, activeReservationObservation, error) {
	taskCondition := store.Condition{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Expected: rawTask}
	// Force append to use an independent slice. A later candidate may use
	// the same shared observations while the winner's conditions are retained.
	observed := eligibilityRecords{view: view, conditions: append(shared[:len(shared):len(shared)], taskCondition)}
	return e.inspectObserved(&observed, control, graph, task, Reservation{}, correctness)
}

// A nonzero own claim is supplied only by the launch barrier after it reads
// its persisted binding. Eligibility then requires that exact active claim.
func (e *ExecutionEligibility) inspectObserved(observed *eligibilityRecords, control ExecutionControl, graph taskGraph, task Task, own Reservation, correctness bool) (EligibilitySnapshot, activeReservationObservation, error) {
	owner, id := task.ProjectID, task.ID
	active, err := readEligibilityReservation(observed, control, id)
	if err != nil {
		return EligibilitySnapshot{}, activeReservationObservation{}, err
	}
	claim := active.claim
	planCurrent, handoff, err := readEligibilitySubjects(observed, task, claim)
	hold, holdErr := observed.Get(TodoistPlacementHoldNamespace, string(id))
	if err := errors.Join(err, holdErr); err != nil {
		return EligibilitySnapshot{}, activeReservationObservation{}, err
	}

	result := EligibilitySnapshot{Task: task, Reason: eligibilityPosition(control, task, graph, claim != own, planCurrent, correctness)}
	if result.Eligible() && hold != nil {
		result.Reason = EligibilityTodoistPlacement
	}
	if result.Eligible() && task.Phase == PhaseBuild && handoff != nil && !handoff.matchesGraph(task, graph) {
		result.Reason = EligibilityGraphSuperseded
	}
	if result.Eligible() {
		for _, prerequisite := range graph.Dependencies[id] {
			ready, err := e.dependencyReady(observed, owner, prerequisite)
			if err != nil {
				return EligibilitySnapshot{}, activeReservationObservation{}, err
			}
			if !ready && result.PrerequisiteID == "" {
				result.Reason, result.PrerequisiteID = EligibilityDependencyUnknown, prerequisite
			}
		}
	}
	result.conditions = observed.conditions
	return result, active, nil
}

func eligibilityPosition(control ExecutionControl, task Task, graph taskGraph, reserved, planCurrent, correctness bool) EligibilityReason {
	switch {
	case control.State != ExecutionEnabled:
		return EligibilityProjectPaused
	case task.Stopped:
		return EligibilityTaskStopped
	case task.FlowCard || task.Phase != PhaseBacklog && task.Phase != PhaseShaping && task.Phase != PhaseBuild && task.Phase != PhaseQA:
		return EligibilityUnsupportedPhase
	case !eligibilityStatus(task, correctness):
		return EligibilityNotQueued
	case reserved:
		return EligibilityReserved
	}
	if task.Phase == PhaseBuild || task.Phase == PhaseQA {
		// Relationship edges currently carry no child kind. Every attached
		// child contributes to its parent's aggregate completion.
		for _, parent := range graph.Parents {
			if parent == task.ID {
				return EligibilityAggregate
			}
		}
	}
	switch {
	case task.Phase == PhaseBuild && task.BuildDecisionVersion == 0:
		return EligibilityBuildUnauthorized
	case !planCurrent:
		return EligibilityPlanSuperseded
	default:
		return EligibilityReady
	}
}

func eligibilityStatus(task Task, correctness bool) bool {
	if correctness {
		return task.Phase == PhaseQA && task.Status == StatusRunning
	}
	return task.Status == StatusQueued
}

func readEligibilityReservation(db recordGetter, control ExecutionControl, id TaskID) (activeReservationObservation, error) {
	active, err := readActiveReservation(db, control.ProjectID, id)
	if errors.Is(err, ErrNotFound) {
		return activeReservationObservation{}, nil
	}
	if err != nil {
		return activeReservationObservation{}, err
	}
	if !validClaimControl(control, active.claim) {
		return activeReservationObservation{}, store.ErrCorrupt
	}
	return active, nil
}

func validClaimControl(control ExecutionControl, claim Reservation) bool {
	return control.Revision != 0 && (control.Revision != 1 || !claim.ReservedAt.Before(control.UpdatedAt))
}

func readEligibilitySubjects(db recordGetter, task Task, claim Reservation) (bool, *ImplementationHandoff, error) {
	if task.FlowCard {
		return true, nil, nil
	}
	if err := validateSplitPublication(db, task.ProjectID, task.ID, task); err != nil {
		return false, nil, err
	}
	var handoff *ImplementationHandoff
	if task.DecisionVersion != 0 {
		decision, err := readDecision(db, task, task.DecisionVersion)
		if err != nil {
			return false, nil, err
		}
		if claim.ID == "" && !decision.reachesCurrentTask(task) ||
			claim.ID != "" && !decision.reachesCurrentTaskWithReservation(task, claim) {
			return false, nil, store.ErrCorrupt
		}
		handoff = decision.Handoff
	} else if !history.reachesFromOriginWithoutDecisions(task, claim) {
		return false, nil, store.ErrCorrupt
	}
	if task.Plan == (PlanVersion{}) {
		return true, handoff, nil
	}
	head, err := readCommittedPlan(db, task, task.Plan)
	if err != nil || head == task.Plan.Version {
		return err == nil, handoff, err
	}
	// A newer committed version makes the selected plan obsolete. A head
	// pointing to missing or invalid metadata is a damaged reference.
	_, _, err = readArtifactVersion(db, task.ProjectID, task.ID, task.Plan.ArtifactID, head)
	return false, handoff, err
}

// eligibilityRecords retains the exact owned bytes used by accepted readers.
type eligibilityRecords struct {
	view       store.RecordView
	conditions []store.Condition
}

func (r *eligibilityRecords) Get(namespace, key string) ([]byte, error) {
	raw, err := r.view.Get(namespace, key)
	if err == nil {
		r.conditions = append(r.conditions, store.Condition{Namespace: namespace, Key: key, Expected: raw})
	}
	return raw, err
}

type proofObservations struct {
	records *eligibilityRecords
	present bool
	failed  bool
}

func (p *proofObservations) get(namespace, key string) ([]byte, error) {
	if p.records == nil {
		return nil, ErrInvalid
	}
	raw, err := p.records.Get(namespace, key)
	p.present = p.present || raw != nil
	p.failed = p.failed || err != nil
	return bytes.Clone(raw), err
}

func (e *ExecutionEligibility) dependencyReady(records *eligibilityRecords, owner project.ID, id TaskID) (bool, error) {
	if e.proofs == nil {
		return false, nil
	}
	observed := proofObservations{records: records}
	defer func() { observed.records = nil }()
	proof, err := e.proofs(owner, id, observed.get)
	if err != nil {
		return false, err
	}
	if proof == (DependencyProof{}) {
		return false, nil
	}
	if proof.ProjectID != owner || proof.PrerequisiteID != id || !observed.present || observed.failed {
		return false, store.ErrCorrupt
	}
	return true, nil
}

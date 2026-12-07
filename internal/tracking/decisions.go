package tracking

import (
	jsonv2 "encoding/json/v2"
	"math"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

type DecisionAction string

const (
	Release         DecisionAction = "release"
	Repair          DecisionAction = "repair"
	RetryQA         DecisionAction = "retry_qa"
	ReturnToShaping DecisionAction = "return_to_shaping"
	Stop            DecisionAction = "stop"
)

// DecisionInput carries the exact subjects the caller presented for review.
type DecisionInput struct {
	Action DecisionAction `json:"action"`
	Actor  string         `json:"actor"`
	Plan   PlanVersion    `json:"plan,omitzero"`
	PR     PRRevision     `json:"pr,omitzero"`
}

// Valid reports whether the decision input fields are well formed.
func (input DecisionInput) Valid() bool {
	return input.Action.valid() && validText(input.Actor, "") && input.Plan.Valid() && input.PR.Valid()
}

type HumanDecision struct {
	ProjectID               project.ID     `json:"project_id"`
	TaskID                  TaskID         `json:"task_id"`
	Version                 uint64         `json:"version"`
	ReviewedRevision        uint64         `json:"reviewed_revision"`
	Action                  DecisionAction `json:"action"`
	Actor                   string         `json:"actor"`
	Plan                    PlanVersion    `json:"plan,omitzero"`
	PR                      PRRevision     `json:"pr,omitzero"`
	RecordedAt              time.Time      `json:"recorded_at"`
	InvestigationFailure    RunID          `json:"investigation_failure,omitempty"`
	PriorInvestigationRetry RunID          `json:"prior_investigation_retry,omitempty"`
}

// RecordHumanDecision is the only operation that releases or authorizes Build.
// Its caller is responsible for authenticating an explicit user action.
func (l *Local) RecordHumanDecision(owner project.ID, taskID TaskID, expectedRevision uint64, input DecisionInput) (Task, HumanDecision, error) {
	if !input.Valid() {
		return Task{}, HumanDecision{}, ErrInvalid
	}
	task, previous, err := l.readWorkflowTask(owner, taskID, expectedRevision)
	if err != nil {
		return Task{}, HumanDecision{}, err
	}
	if task.Stopped {
		return Task{}, HumanDecision{}, ErrTransition
	}
	if input.PR != task.PR {
		return Task{}, HumanDecision{}, ErrConflict
	}
	event := workflowAudit(task, "workflow.human_decision")
	if err := checkDecision(task, input); err != nil {
		return Task{}, HumanDecision{}, err
	}
	var conditions []store.Condition
	if input.Action == ReturnToShaping || input.Action == Stop {
		conditions, err = l.pinnedPlanConditions(task, input.Plan)
	} else {
		conditions, err = l.planConditions(task, input.Plan)
	}
	if err != nil {
		return Task{}, HumanDecision{}, err
	}
	next := decisionResult(task, input)
	decision := HumanDecision{
		ProjectID: owner, TaskID: taskID, Version: next.DecisionVersion, ReviewedRevision: task.Revision,
		Action: input.Action, Actor: input.Actor, Plan: input.Plan, PR: input.PR,
		PriorInvestigationRetry: task.LastInvestigationRetry,
	}
	if input.Action == ReturnToShaping && task.Phase == PhaseShaping {
		decision.InvestigationFailure = task.InvestigationFailure
	}
	next, err = l.commitWorkflow(next, previous, conditions, &decision, event)
	if err != nil {
		return Task{}, HumanDecision{}, err
	}
	return next, decision, nil
}

func (l *Local) pinnedPlanConditions(task Task, plan PlanVersion) ([]store.Condition, error) {
	if plan == (PlanVersion{}) {
		return nil, nil
	}
	_, rawHead, err := readCommittedPlanHead(l.db, task, plan)
	if err != nil {
		return nil, err
	}
	return l.artifactVersionConditions(task.ProjectID, task.ID, plan.ArtifactID, plan.Version, rawHead)
}

func readCommittedPlanHead(db recordGetter, task Task, plan PlanVersion) (uint64, []byte, error) {
	// An append can advance the head without changing the pinned version.
	head, rawHead, err := readArtifactHead(db, task.ProjectID, task.ID, plan.ArtifactID)
	if err == ErrNotFound || (err == nil && plan.Version > head) {
		return 0, nil, store.ErrCorrupt
	}
	return head, rawHead, err
}

func readCommittedPlan(db recordGetter, task Task, plan PlanVersion) (uint64, error) {
	head, _, err := readCommittedPlanHead(db, task, plan)
	if err != nil {
		return 0, err
	}
	_, _, err = readArtifactVersion(db, task.ProjectID, task.ID, plan.ArtifactID, plan.Version)
	return head, err
}

func checkDecision(task Task, input DecisionInput) error {
	switch input.Action {
	case Release:
		if task.Phase != PhaseShaping || task.Status != StatusWaitingForUser {
			return ErrTransition
		}
		if input.Plan == (PlanVersion{}) {
			return ErrInvalid
		}
	case Repair:
		if task.ExternalReview || task.Status != StatusFailed || (task.Phase != PhaseBuild && task.Phase != PhaseQA) {
			return ErrTransition
		}
		if input.Plan != task.Plan {
			return ErrConflict
		}
	case RetryQA:
		if task.Phase != PhaseQA || task.Status != StatusFailed {
			return ErrTransition
		}
		if input.Plan != task.Plan {
			return ErrConflict
		}
	case ReturnToShaping, Stop:
		// Withdrawal references the selected plan, even if its head has
		// moved since the decision that authorized it.
		if input.Plan != task.Plan {
			return ErrConflict
		}
		if input.Action == ReturnToShaping &&
			(task.ExternalReview || (task.Phase != PhaseBuild && task.Phase != PhaseQA && task.Phase != PhaseShip &&
				!(task.Phase == PhaseShaping && task.Status == StatusFailed))) {
			return ErrTransition
		}
	}
	return nil
}

func decisionResult(task Task, input DecisionInput) Task {
	task.DecisionVersion++
	switch input.Action {
	case Release, Repair:
		task.Phase, task.Status, task.Plan = PhaseBuild, StatusQueued, input.Plan
		task.BuildDecisionVersion = task.DecisionVersion
	case RetryQA:
		task.Phase, task.Status = PhaseQA, StatusQueued
	case ReturnToShaping:
		task.Phase, task.Status, task.Plan = PhaseShaping, StatusQueued, PlanVersion{}
		task.BuildDecisionVersion = 0
		if task.InvestigationFailure != "" {
			task.LastInvestigationRetry = task.InvestigationFailure
			task.InvestigationFailure = ""
		}
	case Stop:
		task.Stopped, task.Status = true, StatusBlocked
		task.BuildDecisionVersion = 0
		task.InvestigationFailure = ""
	}
	return task
}

func (l *Local) GetTaskDecision(owner project.ID, taskID TaskID, version uint64) (HumanDecision, error) {
	if version == 0 {
		return HumanDecision{}, ErrInvalid
	}
	task, err := l.GetTask(owner, taskID)
	if err != nil {
		return HumanDecision{}, err
	}
	if version > task.DecisionVersion {
		return HumanDecision{}, ErrNotFound
	}
	return readDecision(l.db, task, version)
}

func readDecision(db recordGetter, task Task, version uint64) (HumanDecision, error) {
	decision, _, err := read(db, decisionNamespace(task.ProjectID, task.ID), versionKey(version), decisionDecoder(db, task))
	if err == ErrNotFound {
		return HumanDecision{}, store.ErrCorrupt
	}
	return decision, err
}

func (l *Local) ListTaskDecisions(owner project.ID, taskID TaskID, page PageRequest) (Page[HumanDecision], error) {
	task, err := l.GetTask(owner, taskID)
	if err != nil {
		return Page[HumanDecision]{}, err
	}
	return listCommittedVersions(l.db, decisionNamespace(owner, taskID), task.DecisionVersion, page, decisionDecoder(l.db, task))
}

func checkBuildAuthorization(db recordGetter, task Task) error {
	if task.BuildDecisionVersion == 0 {
		return ErrConflict
	}
	decision, err := readDecision(db, task, task.BuildDecisionVersion)
	if err != nil {
		return err
	}
	return validateBuildDecision(task, decision)
}

func validateBuildDecision(task Task, decision HumanDecision) error {
	if (decision.Action != Release && decision.Action != Repair) || decision.Plan != task.Plan || decision.PR != task.PR {
		return store.ErrCorrupt
	}
	return nil
}

func (a DecisionAction) valid() bool {
	switch a {
	case Release, Repair, RetryQA, ReturnToShaping, Stop:
		return true
	default:
		return false
	}
}

func decisionNamespace(owner project.ID, task TaskID) string {
	return historyNamespace("decisions", owner, task)
}

// Valid reports whether the fields and subjects can describe a decision at its sequence version.
// Checks requiring the owning task or persisted artifact history are separate.
func (d HumanDecision) Valid() bool {
	if !d.ProjectID.Valid() || !d.TaskID.Valid() || d.Version == 0 ||
		d.ReviewedRevision < d.Version || d.ReviewedRevision == math.MaxUint64 ||
		!d.Action.valid() || !validText(d.Actor, "") || !d.Plan.Valid() || !d.PR.Valid() || d.RecordedAt.IsZero() {
		return false
	}
	if (d.InvestigationFailure != "") != (d.Action == ReturnToShaping && d.Plan == (PlanVersion{})) ||
		d.InvestigationFailure != "" && !d.InvestigationFailure.Valid() ||
		d.PriorInvestigationRetry != "" && (!d.PriorInvestigationRetry.Valid() || d.Version == 1) {
		return false
	}
	return d.reachableFromCreation(false, false, nil) || d.reachableFromCreation(true, false, nil)
}

var decisionDecodeOptions = jsonv2.JoinOptions(
	jsonv2.RejectUnknownMembers(true),
	jsonv2.WithUnmarshalers(jsonv2.UnmarshalFunc(unmarshalInboxTime)),
)

func decisionRecordDecoder(task Task) func(string, string, []byte) (HumanDecision, error) {
	return func(namespace, key string, value []byte) (HumanDecision, error) {
		var decision HumanDecision
		if jsonv2.Unmarshal(value, &decision, decisionDecodeOptions) != nil ||
			!decision.Valid() || decisionNamespace(decision.ProjectID, decision.TaskID) != namespace ||
			key != versionKey(decision.Version) || decision.ReviewedRevision >= task.Revision {
			return HumanDecision{}, store.ErrCorrupt
		}
		if !task.validDecisionSubjects(decision) {
			return HumanDecision{}, store.ErrCorrupt
		}
		return decision, nil
	}
}

func decisionDecoder(db recordGetter, task Task) func(string, string, []byte) (HumanDecision, error) {
	decode := decisionRecordDecoder(task)
	return func(namespace, key string, value []byte) (HumanDecision, error) {
		decision, err := decode(namespace, key, value)
		if err != nil {
			return decision, err
		}
		if decision.InvestigationFailure != "" {
			row, _, err := readInvestigationFailure(db, task, decision.InvestigationFailure, decision.ReviewedRevision, decision.Version)
			if err != nil || row.RetryVersion != decision.Version {
				return HumanDecision{}, store.ErrCorrupt
			}
		}
		if decision.PriorInvestigationRetry != "" {
			row, _, err := readInvestigationFailure(db, task, decision.PriorInvestigationRetry, decision.ReviewedRevision, 0)
			if err != nil || row.RetryVersion >= decision.Version {
				return HumanDecision{}, store.ErrCorrupt
			}
			prior, _, err := read(db, namespace, versionKey(row.RetryVersion), decode)
			if err != nil || prior.InvestigationFailure != decision.PriorInvestigationRetry ||
				prior.ReviewedRevision < row.TransitionRevision || prior.ReviewedRevision >= decision.ReviewedRevision {
				return HumanDecision{}, store.ErrCorrupt
			}
		}

		if plan := decision.Plan; plan != (PlanVersion{}) {
			if _, err := readCommittedPlan(db, task, plan); err != nil {
				return HumanDecision{}, err
			}
		}
		return decision, nil
	}
}

func (task Task) validDecisionSubjects(decision HumanDecision) bool {
	// A linked PR's identity is permanent. Its head can change, and
	// decisions recorded before linking can have an empty PR subject.
	if decision.PR.Identity != "" && decision.PR.Identity != task.PR.Identity ||
		decision.Version == task.DecisionVersion && decision.investigationRetry() != task.LastInvestigationRetry {
		return false
	}
	hasPlan := decision.Plan != (PlanVersion{})
	switch {
	case task.Stopped && decision.Version == task.DecisionVersion:
		return decision.Action == Stop && decision.Plan == task.Plan && decision.PR == task.PR
	case decision.Action == Stop:
		return false
	case decision.Action == RetryQA:
		return hasPlan != task.ExternalReview
	default:
		// Release, Repair, and ReturnToShaping require an internal plan.
		return !task.ExternalReview
	}
}

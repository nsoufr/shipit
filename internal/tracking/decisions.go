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
	// Complete records the user's attestation that the task's work was
	// done outside Shipit's workflow. It is not a delivery.
	Complete DecisionAction = "complete"
)

// DecisionInput carries the exact subjects the caller presented for review.
type DecisionInput struct {
	Action   DecisionAction `json:"action"`
	Actor    string         `json:"actor"`
	Plan     PlanVersion    `json:"plan,omitzero"`
	PR       PRRevision     `json:"pr,omitzero"`
	Review   ReleaseReview  `json:"review,omitzero"`
	PRSource string         `json:"pr_source,omitempty"`
	// Note and Commits belong only to Complete: the required attestation
	// and optional commit references, validated syntactically only.
	Note    string     `json:"note,omitempty"`
	Commits CommitRefs `json:"commits,omitzero"`
}

// Valid reports whether the decision input fields are well formed.
func (input DecisionInput) Valid() bool {
	return input.Action.valid() && validText(input.Actor, "") && input.Plan.Valid() && input.PR.Valid() &&
		(input.Review == (ReleaseReview{}) || input.Action == Release && project.ID(input.Review.GraphRevision).Valid() &&
			(input.Review.SourceCommit == "" || ValidResourceCommit(input.Review.SourceCommit))) &&
		validDecisionPRSource(input.Action, input.Plan, input.PR, input.PRSource) &&
		validCompletion(input.Action, input.Note, input.Commits)
}

type HumanDecision struct {
	ProjectID               project.ID             `json:"project_id"`
	TaskID                  TaskID                 `json:"task_id"`
	Version                 uint64                 `json:"version"`
	ReviewedRevision        uint64                 `json:"reviewed_revision"`
	Action                  DecisionAction         `json:"action"`
	Actor                   string                 `json:"actor"`
	Plan                    PlanVersion            `json:"plan,omitzero"`
	PR                      PRRevision             `json:"pr,omitzero"`
	RecordedAt              time.Time              `json:"recorded_at"`
	InvestigationFailure    RunID                  `json:"investigation_failure,omitempty"`
	PriorInvestigationRetry RunID                  `json:"prior_investigation_retry,omitempty"`
	SplitChild              bool                   `json:"split_child,omitempty"`
	Handoff                 *ImplementationHandoff `json:"handoff,omitempty"`
	QABaseRecovery          *QABaseRecovery        `json:"qa_base_recovery,omitempty"`
	PRSource                string                 `json:"pr_source,omitempty"`
	Note                    string                 `json:"note,omitempty"`
	Commits                 CommitRefs             `json:"commits,omitzero"`
	// Reopened marks a return to shaping from a stopped or completed task,
	// which hands the task to the user instead of queueing an investigation.
	Reopened bool `json:"reopened,omitempty"`
}

// RecordHumanDecision is the only operation that releases or authorizes Build.
// Its caller is responsible for authenticating an explicit user action.
func (l *Local) RecordHumanDecision(owner project.ID, taskID TaskID, expectedRevision uint64, input DecisionInput) (Task, HumanDecision, error) {
	return l.RecordHumanDecisionWithSource(owner, taskID, expectedRevision, input, ProjectRepository{})
}

// RecordHumanDecisionWithSource accepts a canonical source only after the
// trusted daemon has verified the exact Git commit in that source.
func (l *Local) RecordHumanDecisionWithSource(owner project.ID, taskID TaskID, expectedRevision uint64, input DecisionInput, verified ProjectRepository) (Task, HumanDecision, error) {
	return l.recordDecision(owner, taskID, expectedRevision, input, verified, nil)
}

func (l *Local) RetryInvalidatedQA(owner project.ID, taskID TaskID, expectedRevision uint64,
	input DecisionInput, proof QABaseRecovery) (Task, HumanDecision, error) {
	if input.Action != RetryQA || !proof.valid(input.PR) {
		return Task{}, HumanDecision{}, ErrInvalid
	}
	return l.recordDecision(owner, taskID, expectedRevision, input, ProjectRepository{}, &proof)
}

func (l *Local) recordDecision(owner project.ID, taskID TaskID, expectedRevision uint64, input DecisionInput,
	verified ProjectRepository, recovery *QABaseRecovery) (Task, HumanDecision, error) {
	if !input.Valid() {
		return Task{}, HumanDecision{}, ErrInvalid
	}
	if expectedRevision == 0 {
		return Task{}, HumanDecision{}, ErrInvalid
	}
	task, previous, err := l.readTask(owner, taskID)
	if err != nil {
		return Task{}, HumanDecision{}, err
	}
	if task.Revision != expectedRevision || task.Revision == math.MaxUint64 {
		return Task{}, HumanDecision{}, ErrDecisionRevision
	}
	// Name the claim still held by an interrupted investigation, which only
	// an operator's release-claim decision frees. Stop remains available.
	if err := heldInvestigationClaim(l.db, task); err != nil && input.Action != Stop {
		return Task{}, HumanDecision{}, err
	}
	// A QA recovery first records the invalidated attempt, whose state the
	// full check below covers.
	if recovery == nil {
		if err := checkDecisionState(task, input.Action); err != nil {
			return Task{}, HumanDecision{}, err
		}
	}
	if input.PR != task.PR {
		return Task{}, HumanDecision{}, ErrDecisionPR
	}
	var completion []store.Condition
	if input.Action == Complete {
		if completion, err = completionConditions(l.db, task); err != nil {
			return Task{}, HumanDecision{}, err
		}
	}
	var preceding []AuditEvent
	var recoveryConditions []store.Condition
	if recovery != nil {
		recoveryConditions, err = l.qaRecoveryConditions(task, *recovery)
		if err != nil {
			return Task{}, HumanDecision{}, err
		}
		invalidated := workflowAudit(task, "workflow."+string(ReportQAIncomplete))
		task = workflowStepResult(task, ReportQAIncomplete, workflowSteps[ReportQAIncomplete].to, task.PR)
		task.Revision++
		task.UpdatedAt = l.updatedAt(task.UpdatedAt)
		invalidated.Revision, invalidated.At = task.Revision, task.UpdatedAt
		invalidated.Phase, invalidated.Status = task.Phase, task.Status
		preceding = append(preceding, invalidated)
	}
	event := workflowAudit(task, "workflow.human_decision")
	if err := checkDecision(task, input); err != nil {
		return Task{}, HumanDecision{}, err
	}
	if recovery == nil && task.Phase == PhaseQA && (input.Action == RetryQA || input.Action == Repair) {
		recoveryConditions, err = l.qaFailedDecisionConditions(task, input.Action)
		if err != nil {
			return Task{}, HumanDecision{}, err
		}
	}
	var conditions []store.Condition
	if input.Action == ReturnToShaping || input.Action == Stop || input.Action == Complete {
		conditions, err = l.pinnedPlanConditions(task, input.Plan)
	} else if conditions, err = l.planConditions(task, input.Plan); err == ErrConflict {
		err = ErrDecisionPlanHead
	}
	if err != nil {
		return Task{}, HumanDecision{}, err
	}
	conditions = append(conditions, completion...)
	next := decisionResult(task, input)
	decision := HumanDecision{
		ProjectID: owner, TaskID: taskID, Version: next.DecisionVersion, ReviewedRevision: task.Revision,
		Action: input.Action, Actor: input.Actor, Plan: input.Plan, PR: input.PR,
		PriorInvestigationRetry: task.LastInvestigationRetry,
		SplitChild:              task.Split != (SplitOrigin{}),
		QABaseRecovery:          recovery,
		PRSource:                input.PRSource,
		Note:                    input.Note,
		Commits:                 input.Commits,
		Reopened:                input.Action == ReturnToShaping && task.halted(),
	}
	if input.PRSource != "" {
		condition, err := l.selectPRIntakeSource(task, input.PRSource, recovery)
		if err != nil {
			return Task{}, HumanDecision{}, err
		}
		conditions = append(conditions, condition)
	}
	var handoffConditions []store.Condition
	switch input.Action {
	case Release:
		decision.Handoff, handoffConditions, err = l.releaseHandoff(task, input.Review, verified)
	case Repair, RetryQA:
		if task.DecisionVersion == 0 {
			break
		}
		prior, priorErr := readDecision(l.db, task, task.DecisionVersion)
		if priorErr != nil {
			return Task{}, HumanDecision{}, priorErr
		}
		decision.Handoff = prior.Handoff
		if input.Action == RetryQA && decision.PRSource == "" && prior.PR == task.PR && prior.ReviewedRevision >= task.PRHeadRevision {
			decision.PRSource = prior.PRSource
		}
		if input.Action == Repair {
			handoffConditions, err = l.currentHandoffGraph(task, decision.Handoff)
		}
	}
	if err != nil {
		return Task{}, HumanDecision{}, err
	}
	conditions = append(conditions, handoffConditions...)
	if input.Action == ReturnToShaping && task.Phase == PhaseShaping && task.Status == StatusFailed {
		decision.InvestigationFailure = task.InvestigationFailure
	}
	conditions = append(conditions, recoveryConditions...)
	next, err = l.commitWorkflow(next, previous, conditions, &decision, event, preceding...)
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
	if err := checkDecisionState(task, input.Action); err != nil {
		return err
	}
	if input.Action == Release {
		if input.Plan == (PlanVersion{}) {
			return ErrInvalid
		}
		return nil
	}
	// Every other decision references the selected plan, even if its head
	// has moved since the decision that authorized it.
	if input.Plan != task.Plan {
		return ErrDecisionPlan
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
		// Reopening a stopped or completed task hands it to the user
		// instead of queueing another investigation.
		status := StatusQueued
		if task.halted() {
			status = StatusWaitingForUser
		}
		task.Phase, task.Status, task.Plan, task.Stopped = PhaseShaping, status, PlanVersion{}, false
		task.BuildDecisionVersion = 0
		if task.InvestigationFailure != "" {
			task.LastInvestigationRetry = task.InvestigationFailure
			task.InvestigationFailure = ""
		}
	case Stop:
		task.Stopped, task.Status = true, StatusBlocked
		task.BuildDecisionVersion = 0
		task.InvestigationFailure = ""
	case Complete:
		task.Phase, task.Status, task.Stopped = PhaseShip, StatusComplete, false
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

func checkBuildAuthorization(db recordGetter, task Task) (HumanDecision, error) {
	if task.BuildDecisionVersion == 0 {
		return HumanDecision{}, ErrConflict
	}
	decision, err := readDecision(db, task, task.BuildDecisionVersion)
	if err != nil {
		return HumanDecision{}, err
	}
	return decision, validateBuildDecision(task, decision)
}

func validateBuildDecision(task Task, decision HumanDecision) error {
	if (decision.Action != Release && decision.Action != Repair) || decision.Plan != task.Plan || decision.PR != task.PR {
		return store.ErrCorrupt
	}
	return nil
}

func (a DecisionAction) valid() bool {
	switch a {
	case Release, Repair, RetryQA, ReturnToShaping, Stop, Complete:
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
		!d.Action.valid() || !validText(d.Actor, "") || !d.Plan.Valid() || !d.PR.Valid() || d.RecordedAt.IsZero() ||
		!validDecisionPRSource(d.Action, d.Plan, d.PR, d.PRSource) || !validCompletion(d.Action, d.Note, d.Commits) {
		return false
	}
	// Only a plan-free return to shaping retries a failed investigation.
	// Reopening a stopped or completed task records no failure.
	if d.InvestigationFailure != "" && (d.Action != ReturnToShaping || d.Plan != (PlanVersion{}) || d.Reopened) ||
		d.Reopened && d.Action != ReturnToShaping ||
		d.InvestigationFailure != "" && !d.InvestigationFailure.Valid() ||
		d.PriorInvestigationRetry != "" && (!d.PriorInvestigationRetry.Valid() || d.Version == 1) {
		return false
	}
	if d.Handoff != nil && (!d.Handoff.valid(d.ProjectID, d.TaskID) || d.Plan == (PlanVersion{}) ||
		d.Action == Stop || d.Action == ReturnToShaping || d.Action == Complete) {
		return false
	}
	if d.QABaseRecovery != nil && (d.Action != RetryQA || !d.QABaseRecovery.valid(d.PR) ||
		d.ReviewedRevision < 3) {
		return false
	}
	if d.SplitChild {
		return (d.Action != Release && d.Action != Repair && d.Action != RetryQA || d.Handoff != nil) &&
			d.reachableFromCreation(splitOrigin, false, nil)
	}
	return d.reachableFromCreation(internalOrigin, false, nil) || d.reachableFromCreation(externalOrigin, false, nil)
}

func validDecisionPRSource(action DecisionAction, plan PlanVersion, pr PRRevision, source string) bool {
	return source == "" || action == RetryQA && plan == (PlanVersion{}) && pr != (PRRevision{}) && project.ID(source).Valid()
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
		// Carrying a handoff cannot replace the explicit release that selected
		// it. Follow persisted predecessors, including legacy nil handoffs,
		// until an explicit decision ends the carry. Decode each once here.
		for carried := decision; carried.Version > 1 && (carried.Action == Repair || carried.Action == RetryQA); {
			prior, _, err := read(db, namespace, versionKey(carried.Version-1), decode)
			if err != nil || !carried.ReachableAfter(prior) {
				return HumanDecision{}, store.ErrCorrupt
			}
			carried = prior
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

		if proof := decision.QABaseRecovery; proof != nil {
			baseline, err := readQABaseline(db, task.ProjectID, proof.Baseline.Run)
			if err != nil || baseline.TaskID != task.ID || baseline.stageRef() != proof.Baseline ||
				baseline.Subject != proof.Previous || baseline.Plan != decision.Plan || baseline.Split != task.Split ||
				baseline.DecisionVersion != decision.Version-1 || baseline.Outcome != QABaselineSucceeded {
				return HumanDecision{}, store.ErrCorrupt
			}
		}

		if plan := decision.Plan; plan != (PlanVersion{}) {
			if _, err := readCommittedPlan(db, task, plan); err != nil {
				return HumanDecision{}, err
			}
		}
		if decision.Handoff != nil {
			repo, _, err := read(db, projectRepositoryNamespace, string(task.ProjectID), decodeProjectRepository)
			if err != nil || repo != decision.Handoff.Repository {
				return HumanDecision{}, store.ErrCorrupt
			}
			if decision.SplitChild {
				parent := Task{ProjectID: task.ProjectID, ID: task.Split.ParentID}
				if _, err := readCommittedPlan(db, parent, task.Split.SharedPlan); err != nil {
					return HumanDecision{}, err
				}
			}
		}
		return decision, nil
	}
}

func (task Task) validDecisionSubjects(decision HumanDecision) bool {
	// A linked PR's identity is permanent. Its head can change, and
	// decisions recorded before linking can have an empty PR subject.
	if decision.SplitChild != (task.Split != (SplitOrigin{})) || decision.PR.Identity != "" && decision.PR.Identity != task.PR.Identity ||
		decision.Version == task.DecisionVersion && decision.investigationRetry() != task.LastInvestigationRetry {
		return false
	}
	hasPlan := decision.Plan != (PlanVersion{})
	latest := decision.Version == task.DecisionVersion
	switch {
	case !task.FlowCard && latest && (task.Stopped || decision.Action == Stop):
		// Only a later decision reopens or completes a stopped task.
		return task.Stopped && decision.Action == Stop && decision.Plan == task.Plan && decision.PR == task.PR
	case !task.FlowCard && latest && (task.CompletedOutside() || decision.Action == Complete):
		return task.CompletedOutside() && decision.Action == Complete && decision.Plan == task.Plan && decision.PR == task.PR
	case decision.Action == Stop || decision.Action == Complete:
		// Both reference the subjects selected when they were recorded,
		// for internal and external tasks alike.
		return true
	case decision.Action == RetryQA:
		return hasPlan != task.ExternalReview
	default:
		// Release, Repair, and ReturnToShaping require an internal plan.
		return !task.ExternalReview
	}
}

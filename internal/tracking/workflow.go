package tracking

import (
	"encoding/json"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

type Phase string

const (
	PhaseBacklog Phase = "backlog"
	PhaseShaping Phase = "shaping"
	PhaseBuild   Phase = "build"
	PhaseQA      Phase = "qa"
	PhaseShip    Phase = "ship"
	PhaseTAD     Phase = "tad"
)

type Status string

const (
	StatusQueued         Status = "queued"
	StatusRunning        Status = "running"
	StatusWaitingForUser Status = "waiting_for_user"
	StatusBlocked        Status = "blocked"
	StatusFailed         Status = "failed"
	StatusComplete       Status = "complete"
)

// PlanVersion identifies a reviewed artifact version within the task.
type PlanVersion struct {
	ArtifactID ArtifactID `json:"artifact_id"`
	Version    uint64     `json:"version"`
}

// PRRevision identifies a pull request and its exact head. Both values are
// opaque canonical identifiers supplied by the caller for this project.
type PRRevision struct {
	Identity string `json:"identity"`
	Revision string `json:"revision"`
}

type WorkflowStep string

const (
	QueueShaping             WorkflowStep = "shaping_queued"
	StartShaping             WorkflowStep = "shaping_started"
	AwaitShapingDecision     WorkflowStep = "shaping_waiting"
	StartBuild               WorkflowStep = "build_started"
	ReportBuildFailure       WorkflowStep = "build_failed"
	ReportBuildReady         WorkflowStep = "build_ready"
	StartQA                  WorkflowStep = "qa_started"
	ReportQAFindings         WorkflowStep = "qa_findings"
	ReportQAIncomplete       WorkflowStep = "qa_incomplete"
	ReportQAPass             WorkflowStep = "qa_passed"
	failQABaseline           WorkflowStep = "qa_baseline_failed"
	failQACorrectness        WorkflowStep = "qa_correctness_failed"
	failQASpecialized        WorkflowStep = "qa_specialized_failed"
	failQueuedInvestigation  WorkflowStep = "queued_investigation_failed"
	failRunningInvestigation WorkflowStep = "running_investigation_failed"
	// An operator released the claim of an interrupted investigation.
	releaseInterruptedInvestigation WorkflowStep = "interrupted_investigation_released"
)

// WorkflowBackend exposes deterministic operations. The caller must verify
// outcomes and authenticate the user before invoking RecordHumanDecision.
// Actor is an audit label. Neither it nor task or artifact content authenticates
// the caller.
type WorkflowBackend interface {
	CreateExternalReview(owner project.ID, draft NewTask, pr PRRevision) (Task, error)
	TransitionTask(owner project.ID, task TaskID, expectedRevision uint64, step WorkflowStep, pr PRRevision) (Task, error)
	UpdatePRRevision(owner project.ID, task TaskID, expectedRevision uint64, pr PRRevision) (Task, error)
	RecordHumanDecision(owner project.ID, task TaskID, expectedRevision uint64, input DecisionInput) (Task, HumanDecision, error)
	GetTaskDecision(owner project.ID, task TaskID, version uint64) (HumanDecision, error)
	ListTaskDecisions(owner project.ID, task TaskID, page PageRequest) (Page[HumanDecision], error)
}

var _ WorkflowBackend = (*Local)(nil)

type workflowPosition struct {
	phase  Phase
	status Status
}

var workflowSteps = map[WorkflowStep]struct{ from, to workflowPosition }{
	QueueShaping:                    {workflowPosition{PhaseBacklog, StatusQueued}, workflowPosition{PhaseShaping, StatusQueued}},
	StartShaping:                    {workflowPosition{PhaseShaping, StatusQueued}, workflowPosition{PhaseShaping, StatusRunning}},
	AwaitShapingDecision:            {workflowPosition{PhaseShaping, StatusRunning}, workflowPosition{PhaseShaping, StatusWaitingForUser}},
	StartBuild:                      {workflowPosition{PhaseBuild, StatusQueued}, workflowPosition{PhaseBuild, StatusRunning}},
	ReportBuildFailure:              {workflowPosition{PhaseBuild, StatusRunning}, workflowPosition{PhaseBuild, StatusFailed}},
	ReportBuildReady:                {workflowPosition{PhaseBuild, StatusRunning}, workflowPosition{PhaseQA, StatusQueued}},
	StartQA:                         {workflowPosition{PhaseQA, StatusQueued}, workflowPosition{PhaseQA, StatusRunning}},
	ReportQAFindings:                {workflowPosition{PhaseQA, StatusRunning}, workflowPosition{PhaseQA, StatusFailed}},
	ReportQAIncomplete:              {workflowPosition{PhaseQA, StatusRunning}, workflowPosition{PhaseQA, StatusFailed}},
	ReportQAPass:                    {workflowPosition{PhaseQA, StatusRunning}, workflowPosition{PhaseShip, StatusWaitingForUser}},
	failQACorrectness:               {workflowPosition{PhaseQA, StatusRunning}, workflowPosition{PhaseQA, StatusFailed}},
	failQASpecialized:               {workflowPosition{PhaseQA, StatusRunning}, workflowPosition{PhaseQA, StatusFailed}},
	failQABaseline:                  {workflowPosition{PhaseQA, StatusRunning}, workflowPosition{PhaseQA, StatusFailed}},
	failQueuedInvestigation:         {workflowPosition{PhaseShaping, StatusQueued}, workflowPosition{PhaseShaping, StatusFailed}},
	failRunningInvestigation:        {workflowPosition{PhaseShaping, StatusRunning}, workflowPosition{PhaseShaping, StatusFailed}},
	releaseInterruptedInvestigation: {workflowPosition{PhaseShaping, StatusFailed}, workflowPosition{PhaseShaping, StatusWaitingForUser}},
}

// Destination returns the phase and status reached by a recognized reported step.
func (s WorkflowStep) Destination() (Phase, Status, bool) {
	rule, known := workflowSteps[s]
	return rule.to.phase, rule.to.status, known && s.reportable()
}

func (s WorkflowStep) reportable() bool {
	return s != failQueuedInvestigation && s != failRunningInvestigation && s != releaseInterruptedInvestigation &&
		s != failQABaseline && s != failQACorrectness && s != failQASpecialized
}

func (s WorkflowStep) reportsBuildResult() bool {
	return s == ReportBuildReady || s == ReportBuildFailure
}

func (l *Local) CreateExternalReview(owner project.ID, draft NewTask, pr PRRevision) (Task, error) {
	if pr == (PRRevision{}) || !pr.Valid() {
		return Task{}, ErrInvalid
	}
	return l.createTask(owner, draft, Task{Phase: PhaseQA, Status: StatusQueued, ExternalReview: true, PR: pr}, "workflow.external_review_created")
}

// TransitionTask applies one reported step. pr is the current subject, except
// a build result can supply the PR head produced by the build. A failure
// can omit the head to retain the most recently recorded one.
func (l *Local) TransitionTask(owner project.ID, taskID TaskID, expectedRevision uint64, step WorkflowStep, pr PRRevision) (Task, error) {
	return l.transitionTask(owner, taskID, expectedRevision, step, pr, nil)
}

// TransitionTaskForPlan requires the exact plan selected on the reviewed task.
// For an already-linked PR, a build failure supplies either its reviewed head
// or the new head reported by the build.
func (l *Local) TransitionTaskForPlan(owner project.ID, taskID TaskID, expectedRevision uint64, step WorkflowStep, plan PlanVersion, pr PRRevision) (Task, error) {
	if !plan.Valid() {
		return Task{}, ErrInvalid
	}
	return l.transitionTask(owner, taskID, expectedRevision, step, pr, &plan)
}

func (l *Local) transitionTask(owner project.ID, taskID TaskID, expectedRevision uint64, step WorkflowStep, pr PRRevision, plan *PlanVersion) (Task, error) {
	rule, ok := workflowSteps[step]
	if !ok || !step.reportable() || !pr.Valid() || (step == ReportBuildReady && pr == (PRRevision{})) {
		return Task{}, ErrInvalid
	}
	task, previous, err := l.readWorkflowTask(owner, taskID, expectedRevision)
	if err != nil {
		return Task{}, err
	}
	if task.FlowCard || task.halted() || (workflowPosition{task.Phase, task.Status}) != rule.from {
		return Task{}, ErrTransition
	}
	if plan != nil && (*plan != task.Plan || (pr == (PRRevision{}) && task.PR != (PRRevision{}))) {
		return Task{}, ErrConflict
	}
	if step.reportsBuildResult() {
		if pr == (PRRevision{}) {
			pr = task.PR
		}
		if task.PR.Identity != "" && pr.Identity != task.PR.Identity {
			return Task{}, ErrConflict
		}
	} else if pr != task.PR {
		return Task{}, ErrConflict
	}
	var graphConditions []store.Condition
	if task.Phase == PhaseBuild {
		var observed eligibilityRecords
		err := l.db.ReadRecords(func(view store.RecordView) error {
			observed.view = view
			managed, err := readLatestBuild(&observed, task)
			if managed.RunID != "" && managed.Outcome == "" {
				return ErrConflict
			}
			return err
		})
		if err != nil {
			return Task{}, err
		}
		graphConditions = observed.conditions
		decision, err := checkBuildAuthorization(l.db, task)
		if err != nil {
			return Task{}, err
		}
		if step == StartBuild {
			currentGraph, err := l.currentHandoffGraph(task, decision.Handoff)
			if err != nil {
				return Task{}, err
			}
			graphConditions = append(graphConditions, currentGraph...)
		}
	}
	if task.Phase == PhaseQA {
		var observed eligibilityRecords
		err := l.db.ReadRecords(func(view store.RecordView) error {
			observed.view = view
			baseline, err := readLatestQABaseline(&observed, owner, taskID)
			if baseline.blocks(task) {
				return ErrConflict
			}
			return err
		})
		if err != nil {
			return Task{}, err
		}
		graphConditions = append(graphConditions, observed.conditions...)
	}
	conditions, err := l.planConditions(task, task.Plan)
	if err != nil {
		return Task{}, err
	}
	event := workflowAudit(task, "workflow."+string(step))
	return l.commitWorkflow(workflowStepResult(task, step, rule.to, pr), previous, append(conditions, graphConditions...), nil, event)
}

func workflowStepResult(task Task, step WorkflowStep, to workflowPosition, pr PRRevision) Task {
	task.Phase, task.Status, task.PR = to.phase, to.status, pr
	if step.reportsBuildResult() {
		task.BuildDecisionVersion = 0
	}
	if step == releaseInterruptedInvestigation {
		task.InvestigationFailure = ""
	}
	return task
}

// UpdatePRRevision records a fresh head for the current pull request. A changed
// head invalidates Build authority and requeues tasks in QA or Ship.
func (l *Local) UpdatePRRevision(owner project.ID, taskID TaskID, expectedRevision uint64, pr PRRevision) (Task, error) {
	if pr == (PRRevision{}) || !pr.Valid() {
		return Task{}, ErrInvalid
	}
	task, previous, err := l.readWorkflowTask(owner, taskID, expectedRevision)
	if err != nil {
		return Task{}, err
	}
	if task.FlowCard || task.halted() || task.PR == (PRRevision{}) {
		return Task{}, ErrTransition
	}
	if pr.Identity != task.PR.Identity {
		return Task{}, ErrConflict
	}
	if pr == task.PR {
		return task, nil
	}
	event := workflowAudit(task, "workflow.pr_revision_changed")
	return l.commitWorkflow(prRevisionResult(task, pr), previous, nil, nil, event)
}

func prRevisionResult(task Task, pr PRRevision) Task {
	task.PR = pr
	task.PRHeadRevision = task.Revision + 1
	task.BuildDecisionVersion = 0
	if task.Phase == PhaseQA || task.Phase == PhaseShip {
		task.Phase, task.Status = PhaseQA, StatusQueued
	}
	return task
}

func (l *Local) readWorkflowTask(owner project.ID, taskID TaskID, expectedRevision uint64) (Task, []byte, error) {
	if expectedRevision == 0 {
		return Task{}, nil, ErrInvalid
	}
	task, previous, err := l.readTask(owner, taskID)
	if err != nil {
		return Task{}, nil, err
	}
	if task.Revision != expectedRevision || task.Revision == math.MaxUint64 {
		return Task{}, nil, ErrConflict
	}
	return task, previous, nil
}

func workflowAudit(task Task, kind string) AuditEvent {
	return AuditEvent{
		Kind: kind, ProjectID: task.ProjectID, TaskID: task.ID,
		PreviousPhase: task.Phase, PreviousStatus: task.Status, PreviousPR: task.PR,
	}
}

func (l *Local) commitWorkflow(task Task, previous []byte, conditions []store.Condition, decision *HumanDecision, event AuditEvent, preceding ...AuditEvent) (Task, error) {
	task.Revision++
	task.UpdatedAt = l.updatedAt(task.UpdatedAt)
	event.Revision, event.At = task.Revision, task.UpdatedAt
	event.Phase, event.Status, event.PR = task.Phase, task.Status, task.PR

	var changes []store.Change
	if decision != nil {
		decision.RecordedAt = task.UpdatedAt
		data, err := json.Marshal(decision)
		if err != nil {
			return Task{}, ErrInvalid
		}
		namespace, key := decisionNamespace(task.ProjectID, task.ID), versionKey(decision.Version)
		conditions = append(conditions, store.Condition{Namespace: namespace, Key: key})
		changes = append(changes, store.Change{Namespace: namespace, Key: key, Value: data})
		event.DecisionVersion, event.DecisionAction = decision.Version, decision.Action
		if decision.InvestigationFailure != "" {
			condition, change, err := l.investigationRetryWrite(task, *decision)
			if err != nil {
				return Task{}, err
			}
			conditions, changes = append(conditions, condition), append(changes, change)
		}
	}
	value, err := json.Marshal(task)
	if err != nil {
		return Task{}, ErrInvalid
	}
	namespace, key := taskNamespace(task.ProjectID), string(task.ID)
	conditions = append(conditions, store.Condition{Namespace: namespace, Key: key, Expected: previous})
	changes = append(changes, store.Change{Namespace: namespace, Key: key, Value: value})
	if err := commitTracking(l.db, conditions, changes, append(preceding, event)...); err != nil {
		return Task{}, err
	}
	return task, nil
}

func (l *Local) planConditions(task Task, plan PlanVersion) ([]store.Condition, error) {
	if plan == (PlanVersion{}) {
		return nil, nil
	}
	head, rawHead, err := readArtifactHead(l.db, task.ProjectID, task.ID, plan.ArtifactID)
	if err != nil {
		return nil, err
	}
	if head != plan.Version {
		return nil, ErrConflict
	}
	return l.artifactVersionConditions(task.ProjectID, task.ID, plan.ArtifactID, plan.Version, rawHead)
}

// Valid reports whether the plan is absent or identifies an exact version.
func (p PlanVersion) Valid() bool {
	return p == (PlanVersion{}) || (validID(string(p.ArtifactID)) && p.Version != 0)
}

// Valid reports whether the PR is absent or carries a complete subject.
func (p PRRevision) Valid() bool {
	return p == (PRRevision{}) || (validPRIdentifier(p.Identity) && validPRIdentifier(p.Revision))
}

func validPRIdentifier(value string) bool {
	return value != "" && utf8.ValidString(value) && !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func (t Task) validWorkflow() bool {
	if t.FlowCard {
		return flow.ValidName(string(t.Phase)) && t.Phase != "overview" && flow.ValidStatus(string(t.Status)) &&
			t.Plan.Valid() && t.PR.Valid() && t.DecisionVersion < t.Revision &&
			t.PRHeadRevision <= t.Revision && t.PRHeadRevision != 1 &&
			!t.Stopped && t.BuildDecisionVersion == 0 && t.InvestigationFailure == "" &&
			(t.LastInvestigationRetry == "" || t.LastInvestigationRetry.Valid() && t.DecisionVersion != 0 && !t.ExternalReview)
	}
	if t.Split != (SplitOrigin{}) && (t.ExternalReview || t.Phase == PhaseBacklog ||
		t.Revision == 1 && (t.Phase != PhaseShaping || t.Status != StatusWaitingForUser || t.PR != (PRRevision{}))) {
		return false
	}
	if !t.Plan.Valid() || !t.PR.Valid() || t.DecisionVersion >= t.Revision || t.PRHeadRevision > t.Revision || t.PRHeadRevision == 1 ||
		t.Stopped != (t.Status == StatusBlocked) || (t.Stopped && t.DecisionVersion == 0) {
		return false
	}
	if (t.InvestigationFailure != "") != (t.Phase == PhaseShaping && t.Status == StatusFailed) ||
		t.InvestigationFailure != "" && !t.InvestigationFailure.Valid() ||
		t.LastInvestigationRetry != "" && (!t.LastInvestigationRetry.Valid() || t.DecisionVersion == 0 || t.ExternalReview) {
		return false
	}
	hasPlan, hasPR := t.Plan != (PlanVersion{}), t.PR != (PRRevision{})
	buildActive := t.Phase == PhaseBuild && (t.Status == StatusQueued || t.Status == StatusRunning)
	if t.BuildDecisionVersion != 0 && (!buildActive || t.BuildDecisionVersion != t.DecisionVersion) {
		return false
	}
	if buildActive && t.BuildDecisionVersion == 0 && !hasPR {
		return false
	}
	if t.ExternalReview && (hasPlan || (t.Phase != PhaseQA && t.Phase != PhaseShip)) {
		return false
	}
	switch t.Phase {
	case PhaseBacklog:
		return !hasPlan && !hasPR && ((t.Status == StatusQueued && t.DecisionVersion == 0) || t.Stopped)
	case PhaseShaping:
		return !hasPlan && (t.Status == StatusQueued || t.Status == StatusRunning || t.Status == StatusWaitingForUser || t.Status == StatusFailed || t.Stopped)
	case PhaseBuild:
		return hasPlan && t.DecisionVersion != 0 && (t.Status == StatusQueued || t.Status == StatusRunning || t.Status == StatusFailed || t.Stopped)
	case PhaseQA:
		return hasPR && (t.ExternalReview || (hasPlan && t.DecisionVersion != 0)) &&
			(t.Status == StatusQueued || t.Status == StatusRunning || t.Status == StatusFailed || t.Stopped)
	case PhaseShip:
		// Only a Complete decision reaches Ship/complete. It keeps the
		// subjects selected when the user recorded it.
		if t.Status == StatusComplete {
			return !t.Stopped && t.DecisionVersion != 0
		}
		return hasPR && (t.ExternalReview || (hasPlan && t.DecisionVersion != 0)) && (t.Status == StatusWaitingForUser || t.Stopped)
	default:
		return false
	}
}

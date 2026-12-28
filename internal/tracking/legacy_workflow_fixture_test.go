package tracking

import (
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

// Legacy fixture writers seed archived rows for tests of current readers.
type WorkflowStep string

const (
	QueueShaping         WorkflowStep = "shaping_queued"
	StartShaping         WorkflowStep = "shaping_started"
	AwaitShapingDecision WorkflowStep = "shaping_waiting"
	StartBuild           WorkflowStep = "build_started"
	ReportBuildFailure   WorkflowStep = "build_failed"
	ReportBuildReady     WorkflowStep = "build_ready"
	StartQA              WorkflowStep = "qa_started"
)

var archivedDestinations = map[WorkflowStep]struct {
	phase  Phase
	status Status
}{
	QueueShaping:         {PhaseShaping, StatusQueued},
	StartShaping:         {PhaseShaping, StatusRunning},
	AwaitShapingDecision: {PhaseShaping, StatusWaitingForUser},
	StartBuild:           {PhaseBuild, StatusRunning},
	ReportBuildFailure:   {PhaseBuild, StatusFailed},
	ReportBuildReady:     {PhaseQA, StatusQueued},
	StartQA:              {PhaseQA, StatusRunning},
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
func decisionResult(task Task, input HumanDecision) Task {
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

func advance(t *testing.T, l *Local, task Task, step WorkflowStep, pr PRRevision) Task {
	t.Helper()
	event := workflowAudit(task, "workflow."+string(step))
	destination, known := archivedDestinations[step]
	if !known {
		t.Fatalf("unrecognized archived fixture step %q", step)
	}
	task.Phase, task.Status, task.PR = destination.phase, destination.status, pr
	if step == ReportBuildReady || step == ReportBuildFailure {
		task.BuildDecisionVersion = 0
	}
	return writeLegacyFixtureTask(t, l, task, event, nil)
}

func shape(t *testing.T, l *Local, task Task) Task {
	t.Helper()
	task = advance(t, l, task, QueueShaping, task.PR)
	task = advance(t, l, task, StartShaping, task.PR)
	return advance(t, l, task, AwaitShapingDecision, task.PR)
}

func decide(t *testing.T, l *Local, task Task, action DecisionAction, plan PlanVersion) (Task, HumanDecision) {
	t.Helper()
	next, record, err := seedDecision(t, l, task, action, plan, "reviewer")
	require(t, err)
	return next, record
}

func seedDecision(t *testing.T, l *Local, task Task, action DecisionAction, plan PlanVersion, actor string) (Task, HumanDecision, error) {
	t.Helper()
	input := HumanDecision{Action: action, Actor: actor, Plan: plan, PR: task.PR}
	next := decisionResult(task, input)
	decision := HumanDecision{TaskID: task.ID, ProjectID: task.ProjectID, Action: action, Version: next.DecisionVersion,
		ReviewedRevision: task.Revision, Actor: actor, Plan: plan, PR: task.PR, RecordedAt: l.updatedAt(task.UpdatedAt)}
	event := workflowAudit(task, "workflow.human_decision")
	event.DecisionVersion, event.DecisionAction = decision.Version, decision.Action
	next = writeLegacyFixtureTask(t, l, next, event, &decision)
	return next, decision, nil
}

func writeLegacyFixtureTask(t *testing.T, l *Local, task Task, event AuditEvent, decision *HumanDecision) Task {
	t.Helper()
	task.Revision++
	task.UpdatedAt = l.updatedAt(task.UpdatedAt)
	event.Revision, event.At = task.Revision, task.UpdatedAt
	event.Phase, event.Status, event.PR = task.Phase, task.Status, task.PR
	changes := []store.Change{{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Value: fixtureJSON(t, task)}}
	if decision != nil {
		changes = append(changes, store.Change{
			Namespace: decisionNamespace(task.ProjectID, task.ID), Key: versionKey(decision.Version), Value: fixtureJSON(t, *decision),
		})
	}
	require(t, commitTracking(l.db, nil, changes, event))
	return task
}

func seedPRRevision(t *testing.T, l *Local, task Task, pr PRRevision) (Task, error) {
	t.Helper()
	return writeLegacyFixtureTask(t, l, prRevisionResult(task, pr), workflowAudit(task, "workflow.pr_revision_changed"), nil), nil
}

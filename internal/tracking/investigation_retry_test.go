package tracking

import (
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func TestInvestigationRetryMustReviewPublishedFailure(t *testing.T) {
	l, db, task, claim, spec := investigationStoreFixture(t)
	reservations := l.Reservations(reservationSettings(t, ""))
	_, err := reservations.Release(task.ProjectID, claim.ID, claim.Revision, "operator")
	require(t, err)
	for _, title := range []string{"Second draft", "Third draft"} {
		task, err = l.UpdateTask(task.ProjectID, task.ID, task.Revision, TaskDraft{Title: title, Priority: task.Priority})
		require(t, err)
	}
	claim = takeReservation(t, reservations, task)
	run, err := l.BindInvestigation(claim, spec)
	require(t, err)
	require(t, l.FinishInvestigation(task.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationFailed, Message: "preparation failed", Action: "inspect"}))
	failed, err := l.GetTask(task.ProjectID, task.ID)
	require(t, err)
	edited, err := l.UpdateTask(task.ProjectID, task.ID, failed.Revision, TaskDraft{Title: "Updated report", Description: failed.Description, Priority: failed.Priority})
	require(t, err)
	queued, decision, err := l.RecordHumanDecision(task.ProjectID, task.ID, edited.Revision, DecisionInput{Action: ReturnToShaping, Actor: "operator"})
	require(t, err)
	got, err := l.GetTaskDecision(task.ProjectID, task.ID, decision.Version)
	require(t, err)
	assertEqual(t, got.ReviewedRevision, edited.Revision)
	decision.ReviewedRevision = failed.Revision - 1
	if decision.ReviewedRevision <= run.TaskRevision {
		t.Fatal("fixture must place the damaged decision between binding and failure")
	}
	t.Run("latest retry", func(t *testing.T) {
		investigationWriteFault(t, db, decisionNamespace(task.ProjectID, task.ID), versionKey(decision.Version), decision)
		assertInvalidInvestigationRetry(t, l, task, decision.Version)
	})

	investigationWriteFault(t, db, decisionNamespace(task.ProjectID, task.ID), versionKey(got.Version), got)
	running, err := l.TransitionTask(task.ProjectID, task.ID, queued.Revision, StartShaping, queued.PR)
	require(t, err)
	waiting, err := l.TransitionTask(task.ProjectID, task.ID, running.Revision, AwaitShapingDecision, running.PR)
	require(t, err)
	artifacts, err := OpenArtifacts(l, t.TempDir())
	require(t, err)
	plan := planArtifact(t, artifacts, waiting)
	released, _ := decide(t, l, waiting, Release, plan)
	_, returned := decide(t, l, released, ReturnToShaping, plan)
	assertEqual(t, returned.PriorInvestigationRetry, run.ID)
	_, err = l.GetTaskDecision(task.ProjectID, task.ID, returned.Version)
	require(t, err)
	investigationWriteFault(t, db, decisionNamespace(task.ProjectID, task.ID), versionKey(decision.Version), decision)
	t.Run("historical retry", func(t *testing.T) {
		assertInvalidInvestigationRetry(t, l, task, returned.Version)
	})
}

func assertInvalidInvestigationRetry(t *testing.T, l *Local, task Task, version uint64) {
	t.Helper()
	_, err := l.GetTaskDecision(task.ProjectID, task.ID, version)
	assertError(t, err, store.ErrCorrupt)
	_, err = l.ListTaskDecisions(task.ProjectID, task.ID, PageRequest{})
	assertError(t, err, store.ErrCorrupt)
	_, ok, err := l.Reservations(reservationSettings(t, "")).SelectInvestigation(task.ProjectID, nil, func(Task) error {
		t.Fatal("invalid retry advanced to preparation")
		return nil
	})
	assertEqual(t, ok, false)
	assertError(t, err, store.ErrCorrupt)
}

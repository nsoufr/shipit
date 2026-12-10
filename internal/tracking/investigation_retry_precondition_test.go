package tracking

import (
	"errors"
	"testing"
)

// A launched investigation whose process stop was never confirmed leaves the
// task in shaping/failed, but its claim and workspace stay held. Returning
// to shaping must name that precondition instead of a generic conflict.
func TestInvestigationRetryReportsUnconfirmedStop(t *testing.T) {
	l, _, task, claim, spec := investigationStoreFixture(t)
	run, err := l.BindInvestigation(claim, spec)
	require(t, err)
	resources := resourceFixtureSpec()
	resources.CommonDir = spec.CommonDir
	bundle, err := l.BeginRunResources(task.ProjectID, run.ID, resources)
	require(t, err)
	bundle, err = l.AdvanceRunResources(task.ProjectID, run.ID, bundle.Revision, ResourcesReady, resourceFixtureProof())
	require(t, err)
	_, _, err = l.RecordHarnessLaunch(task.ProjectID, run.ID, run.Revision, bundle.Revision, "codex", nil)
	require(t, err)
	require(t, l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{
		Outcome: InvestigationInterrupted, Message: "Shipit cannot confirm that the investigation process stopped.",
		Action: "Inspect the exact run and its process before deciding how to proceed.",
	}))
	failed, err := l.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, failed.Phase, PhaseShaping)
	assertEqual(t, failed.Status, StatusFailed)
	assertEqual(t, failed.InvestigationFailure, run.ID)

	_, _, err = l.RecordHumanDecision(failed.ProjectID, failed.ID, failed.Revision, DecisionInput{Action: ReturnToShaping, Actor: "operator"})
	assertError(t, err, ErrInvestigationUnconfirmed)
	assertError(t, err, ErrConflict)
	if errors.Is(err, ErrInvestigationMismatch) {
		t.Fatalf("unconfirmed stop reported as a record mismatch: %v", err)
	}
	unchanged, err := l.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, unchanged.Revision, failed.Revision)
	assertEqual(t, unchanged.DecisionVersion, uint64(0))
	row, err := readInvestigation(l.db, run.ProjectID, run.ID)
	require(t, err)
	assertEqual(t, row.RetryVersion, uint64(0))
}

func TestInvestigationRetryReportsRecordMismatch(t *testing.T) {
	for _, scenario := range []string{"retry recorded", "later failure"} {
		t.Run(scenario, func(t *testing.T) {
			l, db, task, claim, spec := investigationStoreFixture(t)
			run, err := l.BindInvestigation(claim, spec)
			require(t, err)
			require(t, l.FinishInvestigation(run.ProjectID, run.ID, InvestigationResult{Outcome: InvestigationFailed, Message: "failed", Action: "inspect"}))
			failed, err := l.GetTask(task.ProjectID, task.ID)
			require(t, err)
			row, err := readInvestigation(db, run.ProjectID, run.ID)
			require(t, err)
			if scenario == "retry recorded" {
				row.RetryVersion = 1
			} else {
				row.TransitionRevision = failed.Revision + 1
			}
			investigationWriteFault(t, db, investigationNamespace, string(run.ID), row)
			_, _, err = l.RecordHumanDecision(failed.ProjectID, failed.ID, failed.Revision, DecisionInput{Action: ReturnToShaping, Actor: "operator"})
			assertError(t, err, ErrInvestigationMismatch)
			assertError(t, err, ErrConflict)
			if errors.Is(err, ErrInvestigationUnconfirmed) {
				t.Fatalf("record mismatch reported as an unconfirmed stop: %v", err)
			}
		})
	}
}

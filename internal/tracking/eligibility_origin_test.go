package tracking

import (
	"math"
	"testing"
)

func TestExecutionEligibilityDecisionFreeInternalOrigin(t *testing.T) {
	local, db, _, owner, initial := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	inspector := local.Eligibility(nil)
	expectEligibility(t, inspector, initial, EligibilityReady)

	queued := advance(t, local, initial, QueueShaping, initial.PR)
	expectEligibility(t, inspector, queued, EligibilityReady)
	for _, tc := range []struct {
		name string
		edit func(*Task)
	}{
		{"Shaping at creation", func(task *Task) { task.Revision = initial.Revision }},
		{"linked PR before Build", func(task *Task) { task.PR = PRRevision{Identity: "repo#41", Revision: "a"} }},
		{"description edit without an extra revision", func(task *Task) { task.Description = "Edited task description" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			damaged := queued
			tc.edit(&damaged)
			assertEqual(t, damaged.Valid(), true)
			replaceEligibilityTask(t, db, damaged)
			expectCorruptEligibilityDecision(t, local, damaged)
		})
	}

	replaceEligibilityTask(t, db, initial)
	edited := editEligibilityTask(t, local, initial)
	queued = advance(t, local, edited, QueueShaping, edited.PR)
	expectEligibility(t, inspector, queued, EligibilityReady)
	running := advance(t, local, queued, StartShaping, queued.PR)
	expectEligibility(t, inspector, running, EligibilityNotQueued)
	waiting := advance(t, local, running, AwaitShapingDecision, running.PR)
	expectEligibility(t, inspector, waiting, EligibilityNotQueued)

	// Additional task edits can consume the remaining revisions.
	waiting.Revision = math.MaxUint64
	replaceEligibilityTask(t, db, waiting)
	expectEligibility(t, inspector, waiting, EligibilityNotQueued)
}

func TestExecutionEligibilityDecisionFreeExternalOrigin(t *testing.T) {
	local, db, _, owner, _ := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	inspector := local.Eligibility(nil)
	pr := PRRevision{Identity: "repo#42", Revision: "a"}
	initial, err := local.CreateExternalReview(owner, NewTask{Title: "External review"}, pr)
	require(t, err)
	expectEligibility(t, inspector, initial, EligibilityReady)

	t.Run("failed QA at creation", func(t *testing.T) {
		damaged := initial
		damaged.Status = StatusFailed
		assertEqual(t, damaged.Valid(), true)
		replaceEligibilityTask(t, db, damaged)
		expectCorruptEligibilityDecision(t, local, damaged)
	})
	replaceEligibilityTask(t, db, initial)

	running := advance(t, local, initial, StartQA, pr)
	expectEligibility(t, inspector, running, EligibilityNotQueued)
	ship := advance(t, local, running, ReportQAPass, pr)
	expectEligibility(t, inspector, ship, EligibilityUnsupportedPhase)
	next := PRRevision{Identity: pr.Identity, Revision: "b"}
	requeued, err := local.UpdatePRRevision(owner, ship.ID, ship.Revision, next)
	require(t, err)
	expectEligibility(t, inspector, requeued, EligibilityReady)
	restored, err := local.UpdatePRRevision(owner, ship.ID, requeued.Revision, pr)
	require(t, err)
	expectEligibility(t, inspector, restored, EligibilityReady)

	restored.Revision = math.MaxUint64
	replaceEligibilityTask(t, db, restored)
	expectEligibility(t, inspector, restored, EligibilityReady)
}

func TestExecutionEligibilityDecisionFreeWithdrawal(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, _ = decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, task.PR)
	task = advance(t, local, task, ReportBuildFailure, PRRevision{Identity: "repo#43", Revision: "a"})
	task, _ = decide(t, local, task, ReturnToShaping, plan)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)

	task.DecisionVersion = 0
	assertEqual(t, task.Valid(), true)
	replaceEligibilityTask(t, db, task)
	expectCorruptEligibilityDecision(t, local, task)
}

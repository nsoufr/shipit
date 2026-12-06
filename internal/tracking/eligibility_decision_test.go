package tracking

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func expectCorruptEligibilityDecision(t *testing.T, local *Local, task Task) {
	t.Helper()
	got, err := local.Eligibility(nil).InspectTask(task.ProjectID, task.ID)
	assertError(t, err, store.ErrCorrupt)
	assertEqual(t, got, EligibilitySnapshot{})
}

func replaceEligibilityTask(t *testing.T, db *store.Store, task Task) {
	t.Helper()
	raw, err := json.Marshal(task)
	require(t, err)
	replaceEligibilityRow(t, db, taskNamespace(task.ProjectID), string(task.ID), raw)
}

func editEligibilityTask(t *testing.T, local *Local, task Task) Task {
	t.Helper()
	next, err := local.UpdateTask(task.ProjectID, task.ID, task.Revision, TaskDraft{
		Title: task.Title, Description: "Edited task description", Priority: task.Priority,
	})
	require(t, err)
	return next
}

func TestExecutionEligibilityDecisionTimestamp(t *testing.T) {
	for _, tc := range []struct {
		name       string
		laterEdit  bool
		recordedAt func(Task, HumanDecision) time.Time
	}{
		{"before creation", false, func(task Task, _ HumanDecision) time.Time { return task.CreatedAt.Add(-time.Second) }},
		{"after immediate result", false, func(task Task, _ HumanDecision) time.Time { return task.UpdatedAt.Add(time.Second) }},
		{"before immediate result", false, func(task Task, _ HumanDecision) time.Time { return task.UpdatedAt.Add(-time.Second) }},
		{"after later edit", true, func(task Task, _ HumanDecision) time.Time { return task.UpdatedAt.Add(time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			now := task.CreatedAt.Add(time.Hour)
			local = NewLocal(db, func() time.Time { return now })
			enableEligibilityProject(t, local, owner)
			task = shape(t, local, task)
			task, release := decide(t, local, task, Release, planArtifact(t, artifacts, task))
			expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)
			if tc.laterEdit {
				now = now.Add(time.Hour)
				task = editEligibilityTask(t, local, task)
				expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)
			}
			release.RecordedAt = tc.recordedAt(task, release)
			replaceDecisionRow(t, db, release)
			expectCorruptEligibilityDecision(t, local, task)
		})
	}

	t.Run("subnanosecond timestamp", func(t *testing.T) {
		local, db, artifacts, owner, task := workflowFixture(t)
		now := task.CreatedAt.Add(time.Hour).Truncate(time.Second).Add(time.Nanosecond)
		local = NewLocal(db, func() time.Time { return now })
		enableEligibilityProject(t, local, owner)
		task = shape(t, local, task)
		task, release := decide(t, local, task, Release, planArtifact(t, artifacts, task))
		expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)

		raw, err := json.Marshal(release)
		require(t, err)
		damaged := bytes.Replace(raw, []byte(".000000001Z"), []byte(".0000000011Z"), 1)
		if bytes.Equal(raw, damaged) {
			t.Fatal("decision fixture must carry a nanosecond timestamp")
		}
		replaceEligibilityRow(t, db, decisionNamespace(owner, task.ID), versionKey(release.Version), damaged)
		expectCorruptEligibilityDecision(t, local, task)
	})
}

func TestExecutionEligibilityDecisionExternalRetryHead(t *testing.T) {
	local, db, _, owner, _ := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	pr := PRRevision{Identity: "repo#21", Revision: "a"}
	task, err := local.CreateExternalReview(owner, NewTask{Title: "Contribution"}, pr)
	require(t, err)
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAFindings, pr)
	task, retry := decide(t, local, task, RetryQA, PlanVersion{})
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)

	changed := retry
	changed.PR.Revision = "b"
	replaceDecisionRow(t, db, changed)
	expectCorruptEligibilityDecision(t, local, task)

	replaceDecisionRow(t, db, retry)
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, changed.PR)
	require(t, err)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)

	task = advance(t, local, task, StartQA, changed.PR)
	task = advance(t, local, task, ReportQAPass, changed.PR)
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)
}

func TestExecutionEligibilityDecisionShapingWithdrawal(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, release := decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, task.PR)
	pr := PRRevision{Identity: "repo#22", Revision: "a"}
	task = advance(t, local, task, ReportBuildFailure, pr)
	task, withdrawal := decide(t, local, task, ReturnToShaping, plan)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)

	changed := withdrawal
	changed.Action = Repair
	replaceDecisionRow(t, db, changed)
	expectCorruptEligibilityDecision(t, local, task)

	replaceDecisionRow(t, db, withdrawal)
	task = editEligibilityTask(t, local, task)
	pr.Revision = "b"
	var err error
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)
	task = advance(t, local, task, StartShaping, pr)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityNotQueued)

	task.DecisionVersion = release.Version
	replaceEligibilityTask(t, db, task)
	expectCorruptEligibilityDecision(t, local, task)
}

func TestExecutionEligibilityDecisionReleaseBudget(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	task = shape(t, local, task)
	task, release := decide(t, local, task, Release, planArtifact(t, artifacts, task))
	pr := PRRevision{Identity: "repo#23", Revision: "a"}
	task = advance(t, local, task, StartBuild, task.PR)
	task = advance(t, local, task, ReportBuildReady, pr)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)

	short := release
	short.ReviewedRevision++
	replaceDecisionRow(t, db, short)
	expectCorruptEligibilityDecision(t, local, task)

	replaceDecisionRow(t, db, release)
	task = editEligibilityTask(t, local, task)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)
	task.Revision--
	replaceEligibilityTask(t, db, task)
	expectCorruptEligibilityDecision(t, local, task)
}

func TestExecutionEligibilityDecisionRepairAuthority(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, _ = decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, task.PR)
	pr := PRRevision{Identity: "repo#24", Revision: "a"}
	task = advance(t, local, task, ReportBuildFailure, pr)
	task, repair := decide(t, local, task, Repair, plan)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReady)

	withoutAuthority := task
	withoutAuthority.BuildDecisionVersion = 0
	replaceEligibilityTask(t, db, withoutAuthority)
	expectCorruptEligibilityDecision(t, local, task)
	withoutAuthority.Revision++
	replaceEligibilityTask(t, db, withoutAuthority)
	expectCorruptEligibilityDecision(t, local, task)

	replaceEligibilityTask(t, db, task)
	pr.Revision = "b"
	task, err := local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityBuildUnauthorized)

	pr.Revision = "a"
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityBuildUnauthorized)

	task.Status = StatusRunning
	task.Revision = repair.ReviewedRevision + 3
	replaceEligibilityTask(t, db, task)
	expectCorruptEligibilityDecision(t, local, task)
}

func TestExecutionEligibilityDecisionStopPosition(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	task, _ = decide(t, local, task, Stop, PlanVersion{})
	expectEligibility(t, local.Eligibility(nil), task, EligibilityTaskStopped)
	task = editEligibilityTask(t, local, task)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityTaskStopped)

	// Moving from Backlog to Shaping after Stop is impossible even with
	// enough revisions for the ordinary, non-stopped workflow step.
	task.Phase = PhaseShaping
	replaceEligibilityTask(t, db, task)
	expectCorruptEligibilityDecision(t, local, task)
}

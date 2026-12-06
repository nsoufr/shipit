package tracking

import (
	"math"
	"testing"
	"time"
)

func TestExecutionEligibilityReservationFromOrigin(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit bool
	}{
		{"minimum path", false},
		{"queued edit before the claim", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, db, _, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			task = advance(t, local, task, QueueShaping, task.PR)
			if tc.edit {
				task = editEligibilityTask(t, local, task)
			}
			claim := takeReservation(t, local.Reservations(reservationSettings(t, "")), task)
			task = advance(t, local, task, StartShaping, task.PR)
			task = advance(t, local, task, AwaitShapingDecision, task.PR)
			inspector := local.Eligibility(nil)
			expectEligibility(t, inspector, task, EligibilityNotQueued)
			// With two steps still needed after the claim, the penultimate
			// revision cannot have been queued.
			replaceReservationFixtureField(t, db, claim, "task_revision", task.Revision-1)
			expectCorruptEligibilityDecision(t, local, task)

			// At the largest task revision there is room for the same
			// steps even if the claim revision is very large.
			task.Revision = math.MaxUint64
			replaceEligibilityTask(t, db, task)
			replaceReservationFixtureField(t, db, claim, "task_revision", task.Revision-2)
			expectEligibility(t, inspector, task, EligibilityNotQueued)
			replaceReservationFixtureField(t, db, claim, "task_revision", task.Revision-1)
			expectCorruptEligibilityDecision(t, local, task)
		})
	}
}

func TestExecutionEligibilityReservationDecisionSource(t *testing.T) {
	for _, action := range []DecisionAction{Release, Repair, RetryQA, ReturnToShaping, Stop} {
		t.Run(string(action), func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			var plan PlanVersion
			switch action {
			case RetryQA:
				var err error
				task, err = local.CreateExternalReview(owner, NewTask{Title: "External review"}, PRRevision{Identity: "repo#1", Revision: "a"})
				require(t, err)
			case Repair, ReturnToShaping:
				task = shape(t, local, task)
				plan = planArtifact(t, artifacts, task)
				task, _ = decide(t, local, task, Release, plan)
			case Release:
				task = advance(t, local, task, QueueShaping, task.PR)
			}
			now := task.UpdatedAt.Add(time.Hour)
			local = NewLocal(db, func() time.Time { return now })
			claim := takeReservation(t, local.Reservations(reservationSettings(t, "")), task)
			now = task.UpdatedAt
			switch action {
			case Release:
				task = advance(t, local, task, StartShaping, task.PR)
				task = advance(t, local, task, AwaitShapingDecision, task.PR)
				plan = planArtifact(t, artifacts, task)
			case Repair:
				task = advance(t, local, task, StartBuild, task.PR)
				task = advance(t, local, task, ReportBuildFailure, task.PR)
			case RetryQA:
				task = advance(t, local, task, StartQA, task.PR)
				task = advance(t, local, task, ReportQAIncomplete, task.PR)
			}

			task, decision := decide(t, local, task, action, plan)
			if !claim.ReservedAt.After(decision.RecordedAt) {
				t.Fatal("expected a later reservation timestamp across clock rollback")
			}
			task = editEligibilityTask(t, local, task)
			task = editEligibilityTask(t, local, task)
			reason := EligibilityReserved
			if action == Stop {
				reason = EligibilityTaskStopped
			}
			inspector := local.Eligibility(nil)
			expectEligibility(t, inspector, task, reason)
			switch action {
			case ReturnToShaping:
				assertEqual(t, claim.TaskRevision, decision.ReviewedRevision)
			case Stop:
				assertEqual(t, claim.TaskRevision, decision.ReviewedRevision)
				for _, revision := range []uint64{decision.ReviewedRevision + 1, task.Revision - 1} {
					replaceReservationFixtureField(t, db, claim, "task_revision", revision)
					expectCorruptEligibilityDecision(t, local, task)
				}
			default:
				replaceReservationFixtureField(t, db, claim, "task_revision", decision.ReviewedRevision)
				expectCorruptEligibilityDecision(t, local, task)
				if action == Release {
					// This first Release forces Shaping/running at
					// the preceding revision, before the waiting source.
					replaceReservationFixtureField(t, db, claim, "task_revision", decision.ReviewedRevision-1)
					expectCorruptEligibilityDecision(t, local, task)
				}
			}
		})
	}
}

func TestExecutionEligibilityReservationAfterRelease(t *testing.T) {
	for _, tc := range []struct {
		name         string
		editAt       string
		validAtClaim bool
	}{
		{"shortest Build path", "", false},
		{"additional queued Build edit", "queued", true},
		{"additional edit after the claim", "QA", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			enableEligibilityProject(t, local, owner)
			task = shape(t, local, task)
			task, _ = decide(t, local, task, Release, planArtifact(t, artifacts, task))
			resultRevision := task.Revision
			if tc.editAt == "queued" {
				task = editEligibilityTask(t, local, task)
			}
			claim := takeReservation(t, local.Reservations(reservationSettings(t, "")), task)
			task = advance(t, local, task, StartBuild, task.PR)
			task = advance(t, local, task, ReportBuildReady, PRRevision{Identity: "repo#2", Revision: "a"})
			if tc.editAt == "QA" {
				task = editEligibilityTask(t, local, task)
			}
			inspector := local.Eligibility(nil)
			expectEligibility(t, inspector, task, EligibilityReserved)
			// When the persisted facts permit a queued edit before Build
			// starts, the inspector cannot distinguish which phase was edited.
			replaceReservationFixtureField(t, db, claim, "task_revision", resultRevision+1)
			if tc.validAtClaim {
				expectEligibility(t, inspector, task, EligibilityReserved)
			} else {
				expectCorruptEligibilityDecision(t, local, task)
			}
		})
	}
}

func TestExecutionEligibilityReservationAfterPRChanges(t *testing.T) {
	local, _, _, owner, _ := workflowFixture(t)
	enableEligibilityProject(t, local, owner)
	pr := PRRevision{Identity: "repo#3", Revision: "a"}
	task, err := local.CreateExternalReview(owner, NewTask{Title: "External review"}, pr)
	require(t, err)
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAIncomplete, pr)
	task, _ = decide(t, local, task, RetryQA, PlanVersion{})
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAPass, pr)
	pr.Revision = "b"
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	takeReservation(t, local.Reservations(reservationSettings(t, "")), task)
	pr.Revision = "a"
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAFindings, pr)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityNotQueued)
}

func TestExecutionEligibilityReservationDecisionTime(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	now := task.CreatedAt
	local = NewLocal(db, func() time.Time { return now })
	enableEligibilityProject(t, local, owner)
	claim := takeReservation(t, local.Reservations(reservationSettings(t, "")), task)
	now = now.Add(time.Hour)
	task = shape(t, local, task)
	task, decision := decide(t, local, task, Release, planArtifact(t, artifacts, task))
	if !claim.ReservedAt.Before(decision.RecordedAt) {
		t.Fatal("expected a reservation timestamp before Release")
	}
	task = editEligibilityTask(t, local, task)
	task = editEligibilityTask(t, local, task)
	expectEligibility(t, local.Eligibility(nil), task, EligibilityReserved)
	for _, revision := range []uint64{decision.ReviewedRevision + 1, task.Revision - 1} {
		replaceReservationFixtureField(t, db, claim, "task_revision", revision)
		expectCorruptEligibilityDecision(t, local, task)
	}
}

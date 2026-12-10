package tracking

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

var outsideCommit = strings.Repeat("a", 40)

func refs(values ...string) CommitRefs {
	var r CommitRefs
	copy(r[:], values)
	return r
}

func completeInput(task Task, plan PlanVersion) DecisionInput {
	return DecisionInput{Action: Complete, Actor: "reviewer", Plan: plan, PR: task.PR,
		Note: "Delivered by direct commits on main.", Commits: refs(outsideCommit, "abc1234")}
}

func complete(t *testing.T, local *Local, task Task, plan PlanVersion) (Task, HumanDecision) {
	t.Helper()
	next, decision, err := local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, completeInput(task, plan))
	require(t, err)
	assertEqual(t, next.Phase, PhaseShip)
	assertEqual(t, next.Status, StatusComplete)
	assertEqual(t, next.Stopped, false)
	assertEqual(t, next.CompletedOutside(), true)
	assertEqual(t, next.Plan, plan)
	assertEqual(t, next.BuildDecisionVersion, uint64(0))
	assertEqual(t, decision.Action, Complete)
	assertEqual(t, decision.Note, "Delivered by direct commits on main.")
	assertEqual(t, slices.Equal(decision.Commits.List(), []string{outsideCommit, "abc1234"}), true)
	assertEqual(t, decision.ReachesResult(next), true)
	return next, decision
}

// checkHistory rereads the whole persisted decision history, which validates
// every row against the workflow graph and its successor.
func checkHistory(t *testing.T, local *Local, task Task) []HumanDecision {
	t.Helper()
	current, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, current.Valid(), true)
	page, err := local.ListTaskDecisions(task.ProjectID, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, uint64(len(page.Items)), current.DecisionVersion)
	for i := 1; i < len(page.Items); i++ {
		if !page.Items[i].ReachableAfter(page.Items[i-1]) {
			t.Fatalf("decision %d is not reachable after %d", page.Items[i].Version, page.Items[i-1].Version)
		}
	}
	return page.Items
}

func stoppedBuild(t *testing.T, local *Local, task Task, plan PlanVersion) Task {
	t.Helper()
	task, _ = decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, PRRevision{})
	task, _ = decide(t, local, task, Stop, plan)
	return task
}

// The user's two real cases: a stopped shaping task without a plan and a
// stopped Build task with a selected plan, both delivered outside Shipit.
func TestStoppedTasksAreNotDeadEnds(t *testing.T) {
	t.Run("shaping return", func(t *testing.T) {
		local, _, _, _, task := workflowFixture(t)
		task, _ = decide(t, local, shape(t, local, task), Stop, PlanVersion{})
		assertEqual(t, task.Stopped, true)
		task, decision := decide(t, local, task, ReturnToShaping, PlanVersion{})
		assertEqual(t, task.Phase, PhaseShaping)
		assertEqual(t, task.Status, StatusWaitingForUser)
		assertEqual(t, task.Stopped, false)
		assertEqual(t, decision.InvestigationFailure, RunID(""))
		assertEqual(t, decision.ReachesResult(task), true)
		checkHistory(t, local, task)
		// The reopened task can be stopped again and released.
		task, _ = decide(t, local, task, Stop, PlanVersion{})
		task, _ = decide(t, local, task, ReturnToShaping, PlanVersion{})
		checkHistory(t, local, task)
	})
	t.Run("shaping complete", func(t *testing.T) {
		local, _, _, _, task := workflowFixture(t)
		task, _ = decide(t, local, shape(t, local, task), Stop, PlanVersion{})
		task, _ = complete(t, local, task, PlanVersion{})
		checkHistory(t, local, task)
	})
	t.Run("build complete names the plan", func(t *testing.T) {
		local, _, artifacts, _, task := workflowFixture(t)
		task = shape(t, local, task)
		plan := planArtifact(t, artifacts, task)
		task = stoppedBuild(t, local, task, plan)
		_, _, err := local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, completeInput(task, PlanVersion{}))
		assertError(t, err, ErrDecisionPlan)
		assertError(t, err, ErrConflict)
		task, _ = complete(t, local, task, plan)
		checkHistory(t, local, task)
	})
	t.Run("build return", func(t *testing.T) {
		local, _, artifacts, _, task := workflowFixture(t)
		task = shape(t, local, task)
		plan := planArtifact(t, artifacts, task)
		task = stoppedBuild(t, local, task, plan)
		task, _ = decide(t, local, task, ReturnToShaping, plan)
		assertEqual(t, task.Phase, PhaseShaping)
		assertEqual(t, task.Status, StatusWaitingForUser)
		assertEqual(t, task.Plan, PlanVersion{})
		task, _ = decide(t, local, task, Release, plan)
		assertEqual(t, task.Phase, PhaseBuild)
		checkHistory(t, local, task)
	})
	t.Run("only reopening decisions", func(t *testing.T) {
		local, _, artifacts, _, task := workflowFixture(t)
		task = shape(t, local, task)
		plan := planArtifact(t, artifacts, task)
		task = stoppedBuild(t, local, task, plan)
		for _, action := range []DecisionAction{Stop, Repair, RetryQA, Release} {
			_, _, err := local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, DecisionInput{Action: action, Actor: "reviewer", Plan: plan})
			assertError(t, err, ErrDecisionStopped)
			assertError(t, err, ErrTransition)
		}
		assertEqual(t, slices.Equal(AllowedDecisions(task), []DecisionAction{ReturnToShaping, Complete}), true)
	})
}

func TestCompleteFromEachAllowedState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reach func(*testing.T, *Local, *Artifacts, Task) (Task, PlanVersion)
	}{
		{"backlog queued", func(_ *testing.T, _ *Local, _ *Artifacts, task Task) (Task, PlanVersion) { return task, PlanVersion{} }},
		{"shaping waiting", func(t *testing.T, local *Local, _ *Artifacts, task Task) (Task, PlanVersion) {
			return shape(t, local, task), PlanVersion{}
		}},
		{"build queued", func(t *testing.T, local *Local, artifacts *Artifacts, task Task) (Task, PlanVersion) {
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			return task, plan
		}},
		{"build failed", func(t *testing.T, local *Local, artifacts *Artifacts, task Task) (Task, PlanVersion) {
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			task = advance(t, local, task, StartBuild, PRRevision{})
			return advance(t, local, task, ReportBuildFailure, PRRevision{}), plan
		}},
		{"qa failed", func(t *testing.T, local *Local, artifacts *Artifacts, task Task) (Task, PlanVersion) {
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			task = advance(t, local, task, StartBuild, PRRevision{})
			pr := PRRevision{Identity: "repo#9", Revision: "head"}
			task = advance(t, local, task, ReportBuildReady, pr)
			task = advance(t, local, task, StartQA, pr)
			return advance(t, local, task, ReportQAFindings, pr), plan
		}},
		{"ship waiting", func(t *testing.T, local *Local, artifacts *Artifacts, task Task) (Task, PlanVersion) {
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			task = advance(t, local, task, StartBuild, PRRevision{})
			pr := PRRevision{Identity: "repo#9", Revision: "head"}
			task = advance(t, local, task, ReportBuildReady, pr)
			task = advance(t, local, task, StartQA, pr)
			return advance(t, local, task, ReportQAPass, pr), plan
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, _, artifacts, _, task := workflowFixture(t)
			task, plan := tc.reach(t, local, artifacts, task)
			done, _ := complete(t, local, task, plan)
			checkHistory(t, local, done)
			// A completed task takes no workflow steps or head changes.
			if done.PR != (PRRevision{}) {
				_, err := local.UpdatePRRevision(done.ProjectID, done.ID, done.Revision, PRRevision{Identity: done.PR.Identity, Revision: "later"})
				assertError(t, err, ErrTransition)
			}
			for _, action := range []DecisionAction{Stop, Complete, Repair} {
				input := DecisionInput{Action: action, Actor: "reviewer", Plan: plan, PR: done.PR}
				if action == Complete {
					input = completeInput(done, plan)
				}
				_, _, err := local.RecordHumanDecision(done.ProjectID, done.ID, done.Revision, input)
				assertError(t, err, ErrDecisionState)
			}
			// Reopen the work through shaping.
			reopened, _ := decide(t, local, done, ReturnToShaping, plan)
			assertEqual(t, reopened.Phase, PhaseShaping)
			assertEqual(t, reopened.Status, StatusWaitingForUser)
			assertEqual(t, reopened.CompletedOutside(), false)
			checkHistory(t, local, reopened)
		})
	}
}

func TestCompleteRefusals(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		local, _, artifacts, _, task := workflowFixture(t)
		task = shape(t, local, task)
		plan := planArtifact(t, artifacts, task)
		task, _ = decide(t, local, task, Release, plan)
		task = advance(t, local, task, StartBuild, PRRevision{})
		_, _, err := local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, completeInput(task, plan))
		assertError(t, err, ErrDecisionState)
	})
	t.Run("claim held", func(t *testing.T) {
		f := newDeliveryFixture(t)
		task := createTask(t, f.local, projectID(1))
		takeReservation(t, f.reservations, task)
		_, _, err := f.local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, completeInput(task, PlanVersion{}))
		assertError(t, err, ErrDecisionClaim)
		assertError(t, err, ErrConflict)
	})
	t.Run("delivered", func(t *testing.T) {
		f := newDeliveryFixture(t)
		task, pull := f.task(t, 17)
		f.accept(t, fixtureDeliveryScript, nil)
		run := f.launch(t, task, pull)
		result := f.result()
		require(t, f.local.FinishDelivery(run, true, "", &result))
		task, err := f.local.GetTask(task.ProjectID, task.ID)
		require(t, err)
		assertEqual(t, task.Delivery.State, DeliveryDeployed)
		_, _, err = f.local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, completeInput(task, PlanVersion{}))
		assertError(t, err, ErrDecisionDelivered)
	})
	t.Run("parent", func(t *testing.T) {
		local, _, _, owner, parent := workflowFixture(t)
		child := createTask(t, local, owner)
		require(t, local.AttachTask(owner, child.ID, parent.ID))
		parent, err := local.GetTask(owner, parent.ID)
		require(t, err)
		_, _, err = local.RecordHumanDecision(owner, parent.ID, parent.Revision, completeInput(parent, PlanVersion{}))
		assertError(t, err, ErrDecisionChildren)
		child, err = local.GetTask(owner, child.ID)
		require(t, err)
		complete(t, local, child, PlanVersion{})
		parent, err = local.GetTask(owner, parent.ID)
		require(t, err)
		complete(t, local, parent, PlanVersion{})
	})
	t.Run("invalid note and commits", func(t *testing.T) {
		local, _, _, _, task := workflowFixture(t)
		for _, input := range []DecisionInput{
			{Action: Complete, Actor: "reviewer"},
			{Action: Complete, Actor: "reviewer", Note: " "},
			{Action: Complete, Actor: "reviewer", Note: "done", Commits: refs("xyz1234")},
			{Action: Complete, Actor: "reviewer", Note: "done", Commits: refs("ABC1234")},
			{Action: Complete, Actor: "reviewer", Note: "done", Commits: refs("abc12")},
			{Action: Complete, Actor: "reviewer", Note: "done", Commits: refs("abc1234", "abc1234")},
			{Action: Complete, Actor: "reviewer", Note: strings.Repeat("n", maxDecisionNote+1)},
			{Action: Stop, Actor: "reviewer", Note: "not for stop"},
			{Action: Stop, Actor: "reviewer", Commits: refs("abc1234")},
		} {
			_, _, err := local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, input)
			assertError(t, err, ErrInvalid)
		}
	})
}

func TestDecisionErrorsNameTheCause(t *testing.T) {
	local, _, artifacts, _, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	_, _, err := local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision-1, DecisionInput{Action: Stop, Actor: "reviewer"})
	assertError(t, err, ErrDecisionRevision)
	assertError(t, err, ErrConflict)
	_, _, err = local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, DecisionInput{Action: Repair, Actor: "reviewer"})
	assertError(t, err, ErrDecisionState)
	assertError(t, err, ErrTransition)
	_, _, err = local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "reviewer", PR: PRRevision{Identity: "repo#1", Revision: "head"}})
	assertError(t, err, ErrDecisionPR)
	revised, err := artifacts.AppendArtifact(task.ProjectID, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Implementation plan"}, strings.NewReader("Plan v2"))
	require(t, err)
	assertEqual(t, revised.Version, uint64(2))
	_, _, err = local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, DecisionInput{Action: Release, Actor: "reviewer", Plan: plan})
	assertError(t, err, ErrDecisionPlanHead)
	built, _ := decide(t, local, task, Release, PlanVersion{ArtifactID: plan.ArtifactID, Version: 2})
	_, _, err = local.RecordHumanDecision(built.ProjectID, built.ID, built.Revision, DecisionInput{Action: Stop, Actor: "reviewer"})
	assertError(t, err, ErrDecisionPlan)
	stopped, _ := decide(t, local, built, Stop, built.Plan)
	_, _, err = local.RecordHumanDecision(stopped.ProjectID, stopped.ID, stopped.Revision, DecisionInput{Action: Stop, Actor: "reviewer", Plan: built.Plan})
	assertError(t, err, ErrDecisionStopped)
	// A genuine race keeps the generic conflict.
	if errors.Is(ErrConflict, ErrDecisionRevision) {
		t.Fatal("the generic conflict must not carry a specific cause")
	}
}

func TestAllowedDecisionsMatrix(t *testing.T) {
	plan := historyPlan
	pr := historyPR
	for _, tc := range []struct {
		task Task
		want []DecisionAction
	}{
		{Task{Phase: PhaseBacklog, Status: StatusQueued}, []DecisionAction{Stop, Complete}},
		{Task{Phase: PhaseShaping, Status: StatusRunning}, []DecisionAction{Stop}},
		{Task{Phase: PhaseShaping, Status: StatusWaitingForUser}, []DecisionAction{Release, Stop, Complete}},
		{Task{Phase: PhaseShaping, Status: StatusFailed}, []DecisionAction{ReturnToShaping, Stop, Complete}},
		{Task{Phase: PhaseBuild, Status: StatusFailed, Plan: plan}, []DecisionAction{Repair, ReturnToShaping, Stop, Complete}},
		{Task{Phase: PhaseQA, Status: StatusFailed, Plan: plan, PR: pr}, []DecisionAction{Repair, RetryQA, ReturnToShaping, Stop, Complete}},
		{Task{Phase: PhaseQA, Status: StatusFailed, PR: pr, ExternalReview: true}, []DecisionAction{RetryQA, Stop, Complete}},
		{Task{Phase: PhaseShip, Status: StatusWaitingForUser, Plan: plan, PR: pr}, []DecisionAction{ReturnToShaping, Stop, Complete}},
		{Task{Phase: PhaseBuild, Status: StatusBlocked, Plan: plan, Stopped: true}, []DecisionAction{ReturnToShaping, Complete}},
		{Task{Phase: PhaseQA, Status: StatusBlocked, PR: pr, ExternalReview: true, Stopped: true}, []DecisionAction{Complete}},
		{Task{Phase: PhaseShip, Status: StatusComplete}, []DecisionAction{ReturnToShaping}},
		{Task{Phase: PhaseShip, Status: StatusComplete, PR: pr, ExternalReview: true}, nil},
	} {
		if got := AllowedDecisions(tc.task); !slices.Equal(got, tc.want) {
			t.Errorf("%s/%s stopped=%v external=%v: got %v, want %v", tc.task.Phase, tc.task.Status, tc.task.Stopped, tc.task.ExternalReview, got, tc.want)
		}
	}
}

// The board carries the decisions the daemon's own check allows, and a task
// completed outside Shipit shows in Ship as done without delivery.
func TestOverviewCardsCarryAllowedDecisions(t *testing.T) {
	local, _, _, _, task := workflowFixture(t)
	task, _ = decide(t, local, shape(t, local, task), Stop, PlanVersion{})
	card := func(phase Phase) OverviewCard {
		t.Helper()
		s, err := local.Overview(t.Context(), OverviewRequest{ProjectID: task.ProjectID, Phase: phase})
		require(t, err)
		for _, c := range s.Cards {
			if c.TaskID == task.ID {
				assertEqual(t, s.Matches(OverviewRequest{ProjectID: task.ProjectID, Phase: phase}), true)
				return c
			}
		}
		t.Fatalf("task missing from %s", phase)
		return OverviewCard{}
	}
	got := card(PhaseShaping)
	assertEqual(t, slices.Equal(got.Decisions, []DecisionAction{ReturnToShaping, Complete}), true)
	assertEqual(t, got.Summary, "")
	task, _ = complete(t, local, task, PlanVersion{})
	got = card(PhaseShip)
	assertEqual(t, got.Status, StatusComplete)
	assertEqual(t, got.Summary, "Done outside Shipit")
	assertEqual(t, slices.Equal(got.Decisions, []DecisionAction{ReturnToShaping}), true)
}

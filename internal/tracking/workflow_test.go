package tracking

import (
	"encoding/json"
	"fmt"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"strings"
	"testing"
)

func TestNewTaskWorkflowDefaults(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	task, err := local.CreateTask(owner, NewTask{Title: "Investigate report", OriginalReport: "Original report"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["phase"] != "backlog" || fields["status"] != "queued" {
		t.Fatalf("new task workflow is phase %v and status %v, want backlog/queued", fields["phase"], fields["status"])
	}
}

func workflowFixture(t *testing.T) (*Local, *store.Store, *Artifacts, project.ID, Task) {
	t.Helper()
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	artifacts, err := OpenArtifacts(local, t.TempDir())
	require(t, err)
	return local, db, artifacts, owner, createTask(t, local, owner)
}

func advance(t *testing.T, local *Local, task Task, step WorkflowStep, pr PRRevision) Task {
	t.Helper()
	next, err := local.TransitionTask(task.ProjectID, task.ID, task.Revision, step, pr)
	require(t, err)
	assertEqual(t, next.Revision, task.Revision+1)
	return next
}

func shape(t *testing.T, local *Local, task Task) Task {
	t.Helper()
	task = advance(t, local, task, QueueShaping, task.PR)
	task = advance(t, local, task, StartShaping, task.PR)
	return advance(t, local, task, AwaitShapingDecision, task.PR)
}

func planArtifact(t *testing.T, artifacts *Artifacts, task Task) PlanVersion {
	t.Helper()
	artifact, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Implementation plan"}, strings.NewReader("Plan v1"))
	require(t, err)
	return PlanVersion{ArtifactID: artifact.ID, Version: artifact.Version}
}

func decide(t *testing.T, local *Local, task Task, action DecisionAction, plan PlanVersion) (Task, HumanDecision) {
	t.Helper()
	next, decision, err := local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, DecisionInput{
		Action: action, Actor: "reviewer", Plan: plan, PR: task.PR,
	})
	require(t, err)
	assertEqual(t, next.Revision, task.Revision+1)
	assertEqual(t, decision.Version, task.DecisionVersion+1)
	assertEqual(t, decision.ReviewedRevision, task.Revision)
	assertEqual(t, decision.Action, action)
	assertEqual(t, decision.Actor, "reviewer")
	assertEqual(t, decision.Plan, plan)
	assertEqual(t, decision.PR, task.PR)
	return next, decision
}

func TestWorkflowReleaseBuildAndQARequireCurrentSubjects(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	task = shape(t, local, task)
	assertEqual(t, task.Phase, PhaseShaping)
	assertEqual(t, task.Status, StatusWaitingForUser)
	_, err := local.TransitionTask(owner, task.ID, task.Revision, StartBuild, PRRevision{})
	assertError(t, err, ErrTransition)

	other := createTask(t, local, owner)
	crossTask := planArtifact(t, artifacts, other)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Release, Actor: "reviewer", Plan: crossTask})
	assertError(t, err, ErrNotFound)

	plan := planArtifact(t, artifacts, task)
	task, release := decide(t, local, task, Release, plan)
	assertEqual(t, task.Phase, PhaseBuild)
	assertEqual(t, task.Status, StatusQueued)
	assertEqual(t, task.Plan, plan)
	task = advance(t, local, task, StartBuild, PRRevision{})
	task = advance(t, local, task, ReportBuildFailure, PRRevision{})
	assertEqual(t, task.Status, StatusFailed)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, StartBuild, PRRevision{})
	assertError(t, err, ErrTransition)
	task, buildRepair := decide(t, local, task, Repair, plan)
	task = advance(t, local, task, StartBuild, PRRevision{})
	pr := PRRevision{Identity: "repo#7", Revision: "head1"}
	task = advance(t, local, task, ReportBuildReady, pr)
	assertEqual(t, task.Phase, PhaseQA)
	task = advance(t, local, task, StartQA, pr)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, ReportQAPass, PRRevision{Identity: "repo#7", Revision: "older"})
	assertError(t, err, ErrConflict)
	task = advance(t, local, task, ReportQAFindings, pr)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, StartQA, pr)
	assertError(t, err, ErrTransition)
	task, qaRepair := decide(t, local, task, Repair, plan)
	task = advance(t, local, task, StartBuild, pr)
	pr.Revision = "head2"
	task = advance(t, local, task, ReportBuildReady, pr)
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAPass, pr)
	assertEqual(t, task.Phase, PhaseShip)
	assertEqual(t, task.Status, StatusWaitingForUser)
	assertEqual(t, task.OriginalReport, "Original report")

	first, err := local.ListTaskDecisions(owner, task.ID, PageRequest{Limit: 2})
	require(t, err)
	assertEqual(t, first.Items, []HumanDecision{release, buildRepair})
	last, err := local.ListTaskDecisions(owner, task.ID, PageRequest{Cursor: first.NextCursor})
	require(t, err)
	assertEqual(t, last, Page[HumanDecision]{Items: []HumanDecision{qaRepair}})
	_, err = local.ListTaskDecisions(owner, other.ID, PageRequest{Cursor: first.NextCursor})
	assertError(t, err, ErrInvalid)

	events, err := db.Events(0, 50)
	require(t, err)
	decisions := make([]uint64, 0)
	for _, event := range events {
		var audit AuditEvent
		require(t, json.Unmarshal(event.Data, &audit))
		if audit.DecisionVersion != 0 {
			decisions = append(decisions, audit.DecisionVersion)
			assertEqual(t, audit.Kind, "workflow.human_decision")
		}
	}
	assertEqual(t, decisions, []uint64{1, 2, 3})
}

func TestWorkflowRevisedPlanPreventsStaleReleaseAndBuildProgress(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, first := decide(t, local, task, Release, plan)
	v2, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Revised plan"}, strings.NewReader("v2"))
	require(t, err)
	before, err := db.Events(0, 100)
	require(t, err)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, StartBuild, PRRevision{})
	assertError(t, err, ErrConflict)
	after, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, after, before)

	current := PlanVersion{ArtifactID: v2.ID, Version: v2.Version}
	task, withdrawal := decide(t, local, task, ReturnToShaping, plan)
	assertEqual(t, withdrawal.Plan, first.Plan)
	task = advance(t, local, task, StartShaping, PRRevision{})
	task = advance(t, local, task, AwaitShapingDecision, PRRevision{})
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Release, Actor: "reviewer", Plan: plan})
	assertError(t, err, ErrConflict)
	task, _ = decide(t, local, task, Release, current)
	task = advance(t, local, task, StartBuild, PRRevision{})
	_, err = artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Plan v3"}, strings.NewReader("v3"))
	require(t, err)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, ReportBuildReady, PRRevision{Identity: "repo#7", Revision: "head"})
	assertError(t, err, ErrConflict)
	got, err := local.GetTaskDecision(owner, task.ID, first.Version)
	require(t, err)
	assertEqual(t, got, first)
	task, _ = decide(t, local, task, Stop, current)
	assertEqual(t, task.Status, StatusBlocked)
}

func TestWorkflowExternalQARevisionsAndStop(t *testing.T) {
	local, db, _, owner, _ := workflowFixture(t)
	pr := PRRevision{Identity: "repo#external", Revision: "head1"}
	task, err := local.CreateExternalReview(owner, NewTask{Title: "Review outside contribution"}, pr)
	require(t, err)
	assertEqual(t, task.Phase, PhaseQA)
	assertEqual(t, task.Status, StatusQueued)
	assertEqual(t, task.ExternalReview, true)
	assertEqual(t, task.Plan, PlanVersion{})
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAIncomplete, pr)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Repair, Actor: "reviewer", PR: pr})
	assertError(t, err, ErrTransition)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: ReturnToShaping, Actor: "reviewer", PR: pr})
	assertError(t, err, ErrTransition)
	task, retry := decide(t, local, task, RetryQA, PlanVersion{})
	task = advance(t, local, task, StartQA, pr)
	started := task.Revision
	pr.Revision = "head2"
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	assertEqual(t, task.Phase, PhaseQA)
	assertEqual(t, task.Status, StatusQueued)
	_, err = local.TransitionTask(owner, task.ID, started, ReportQAPass, retry.PR)
	assertError(t, err, ErrConflict)
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAPass, pr)
	pr.Revision = "head3"
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	assertEqual(t, task.Phase, PhaseQA)
	assertEqual(t, task.Status, StatusQueued)
	task, stop := decide(t, local, task, Stop, PlanVersion{})
	assertEqual(t, task.Stopped, true)
	assertEqual(t, task.Status, StatusBlocked)
	before, err := db.Events(0, 100)
	require(t, err)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, StartQA, pr)
	assertError(t, err, ErrTransition)
	pr.Revision = "head4"
	_, err = local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	assertError(t, err, ErrTransition)
	after, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, after, before)
	got, err := local.ListTaskDecisions(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, got.Items, []HumanDecision{retry, stop})
}

func TestWorkflowBuildAuthorizationCannotSurvivePRHeadChanges(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("already-running=%t", running), func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			task = advance(t, local, task, StartBuild, PRRevision{})
			headA := PRRevision{Identity: "repo#7", Revision: "head-a"}
			task = advance(t, local, task, ReportBuildReady, headA)
			task = advance(t, local, task, StartQA, headA)
			task = advance(t, local, task, ReportQAFindings, headA)
			task, repair := decide(t, local, task, Repair, plan)
			step := StartBuild
			if running {
				task = advance(t, local, task, StartBuild, headA)
				step = ReportBuildReady
			}
			oldRevision := task.Revision
			headB := PRRevision{Identity: headA.Identity, Revision: "head-b"}
			next, err := local.UpdatePRRevision(owner, task.ID, task.Revision, headB)
			require(t, err)
			assertEqual(t, next.Revision, oldRevision+1)
			assertEqual(t, next.Phase, PhaseBuild)
			assertEqual(t, next.Status, task.Status)
			_, err = local.TransitionTask(owner, task.ID, oldRevision, step, headA)
			assertError(t, err, ErrConflict)
			task, err = local.UpdatePRRevision(owner, task.ID, next.Revision, headA)
			require(t, err)
			before, err := db.Events(0, 100)
			require(t, err)
			_, err = local.TransitionTask(owner, task.ID, task.Revision, step, headA)
			assertError(t, err, ErrConflict)
			after, err := db.Events(0, 100)
			require(t, err)
			assertEqual(t, after, before)
			got, err := local.GetTaskDecision(owner, task.ID, repair.Version)
			require(t, err)
			assertEqual(t, got, repair)
			task, _ = decide(t, local, task, ReturnToShaping, plan)
			assertEqual(t, task.Phase, PhaseShaping)
			assertEqual(t, task.PR, headA)
			task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, headB)
			require(t, err)
			assertEqual(t, task.Phase, PhaseShaping)
			assertEqual(t, task.Status, StatusQueued)
			assertEqual(t, task.PR, headB)
		})
	}
}

func TestWorkflowFailedBuildRecordsThePRSubjectForRepair(t *testing.T) {
	local, _, artifacts, owner, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, _ = decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, PRRevision{})
	headA := PRRevision{Identity: "repo#7", Revision: "head-a"}
	task = advance(t, local, task, ReportBuildFailure, headA)
	assertEqual(t, task.PR, headA)
	assertEqual(t, task.Status, StatusFailed)
	_, _, err := local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Repair, Actor: "reviewer", Plan: plan})
	assertError(t, err, ErrConflict)
	task, _ = decide(t, local, task, Repair, plan)
	task = advance(t, local, task, StartBuild, headA)
	wrongPR := PRRevision{Identity: "repo#8", Revision: "head-b"}
	_, err = local.TransitionTask(owner, task.ID, task.Revision, ReportBuildFailure, wrongPR)
	assertError(t, err, ErrConflict)
	task = advance(t, local, task, ReportBuildFailure, PRRevision{})
	assertEqual(t, task.PR, headA)
	headB := PRRevision{Identity: headA.Identity, Revision: "head-b"}
	task, err = local.UpdatePRRevision(owner, task.ID, task.Revision, headB)
	require(t, err)
	assertEqual(t, task.Status, StatusFailed)
	assertEqual(t, task.PR, headB)
	_, repair := decide(t, local, task, Repair, plan)
	assertEqual(t, repair.PR, headB)
}

func TestWorkflowDecisionPagesTrackCommittedSequence(t *testing.T) {
	local, _, artifacts, owner, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	var decisions []HumanDecision
	for range MaxPageSize/2 + 1 {
		var decision HumanDecision
		task, decision = decide(t, local, task, Release, plan)
		decisions = append(decisions, decision)
		task, decision = decide(t, local, task, ReturnToShaping, plan)
		decisions = append(decisions, decision)
		task = advance(t, local, task, StartShaping, task.PR)
		task = advance(t, local, task, AwaitShapingDecision, task.PR)
	}
	first, err := local.ListTaskDecisions(owner, task.ID, PageRequest{Limit: MaxPageSize})
	require(t, err)
	assertEqual(t, first.Items, decisions[:MaxPageSize])
	task, last := decide(t, local, task, Release, plan)
	decisions = append(decisions, last)
	tail, err := local.ListTaskDecisions(owner, task.ID, PageRequest{Cursor: first.NextCursor, Limit: MaxPageSize})
	require(t, err)
	assertEqual(t, tail, Page[HumanDecision]{Items: decisions[MaxPageSize:]})
	_, err = local.ListTaskDecisions(owner, task.ID, PageRequest{Limit: MaxPageSize + 1})
	assertError(t, err, ErrInvalid)
}

func TestExplicitWorkflowSubjectsPreserveLocalTransitionContract(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, _ = decide(t, local, task, Release, plan)
	events, err := db.Events(0, 100)
	require(t, err)
	for _, tc := range []struct {
		plan PlanVersion
		err  error
	}{
		{PlanVersion{ArtifactID: plan.ArtifactID}, ErrInvalid},
		{PlanVersion{ArtifactID: plan.ArtifactID, Version: plan.Version + 1}, ErrConflict},
		{PlanVersion{}, ErrConflict},
	} {
		got, err := local.TransitionTaskForPlan(owner, task.ID, task.Revision, StartBuild, tc.plan, PRRevision{})
		assertError(t, err, tc.err)
		assertEqual(t, got, Task{})
	}
	current, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, current, task)
	currentEvents, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, currentEvents, events)

	task, err = local.TransitionTaskForPlan(owner, task.ID, task.Revision, StartBuild, plan, PRRevision{})
	require(t, err)
	pr := PRRevision{Identity: "repo#1", Revision: "one"}
	task, err = local.TransitionTaskForPlan(owner, task.ID, task.Revision, ReportBuildFailure, plan, pr)
	require(t, err)
	task, _ = decide(t, local, task, Repair, plan)
	task, err = local.TransitionTaskForPlan(owner, task.ID, task.Revision, StartBuild, plan, pr)
	require(t, err)
	_, err = local.TransitionTaskForPlan(owner, task.ID, task.Revision, ReportBuildFailure, plan, PRRevision{})
	assertError(t, err, ErrConflict)
	next := advance(t, local, task, ReportBuildFailure, PRRevision{})
	assertEqual(t, next.PR, pr)
	assertEqual(t, next.Status, StatusFailed)
}

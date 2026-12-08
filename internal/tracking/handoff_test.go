package tracking

import (
	"encoding/json"
	"errors"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func TestLegacyGraphReviewFencesRelease(t *testing.T) {
	local, db, artifacts, owner, original := workflowFixture(t)
	task := shape(t, local, original)
	peer := createTask(t, local, owner)
	plan := planArtifact(t, artifacts, task)
	review := releaseReviewFixture(t, local, task, "", plan)
	require(t, local.AddDependency(owner, task.ID, peer.ID))
	_, _, err := local.RecordHumanDecision(owner, task.ID, task.Revision, review)
	assertError(t, err, ErrConflict)

	review = releaseReviewFixture(t, local, task, "", plan)
	concurrent := NewLocal(db, func() time.Time {
		require(t, local.RemoveDependency(owner, task.ID, peer.ID))
		return fixtureTime
	})
	_, _, err = concurrent.RecordHumanDecision(owner, task.ID, task.Revision, review)
	assertError(t, err, ErrConflict)
	got, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, task)

	review = releaseReviewFixture(t, local, task, "", plan)
	next, decision, err := local.RecordHumanDecision(owner, task.ID, task.Revision, review)
	require(t, err)
	assertEqual(t, next.Phase, PhaseBuild)
	assertEqual(t, next.Status, StatusQueued)
	assertEqual(t, decision.Version, uint64(1))
	assertEqual(t, decision.Handoff, (*ImplementationHandoff)(nil))
}

func TestSplitPublicationKeepsParentGraphPlanAndIDAtomic(t *testing.T) {
	for _, race := range []string{"parent edit", "plan append", "other graph edit", "same child"} {
		t.Run(race, func(t *testing.T) {
			local, db, artifacts, owner, parent := workflowFixture(t)
			parent = shape(t, local, parent)
			input := SplitInput{ChildID: taskID(800), Scope: "Original child scope", SplitOrigin: SplitOrigin{
				ParentID: parent.ID, ParentRevision: parent.Revision, SharedPlan: planArtifact(t, artifacts, parent),
				Title: "Independent implementation", Actor: "Human planner",
			}}
			entered, resume := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			defer unblock()
			contender := NewLocal(db, func() time.Time {
				close(entered)
				<-resume
				return fixtureTime
			})
			done := make(chan error, 1)
			go func() {
				_, err := contender.SplitTask(owner, input)
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("split never reached the transaction boundary")
			}
			switch race {
			case "parent edit":
				_, err := local.UpdateTask(owner, parent.ID, parent.Revision, TaskDraft{Title: "Edited concurrently"})
				require(t, err)
			case "plan append":
				_, err := artifacts.AppendArtifact(owner, parent.ID, input.SharedPlan.ArtifactID, ArtifactDraft{Title: "Updated plan"}, strings.NewReader("new"))
				require(t, err)
			case "other graph edit":
				other := createTask(t, local, owner)
				require(t, local.AttachTask(owner, other.ID, parent.ID))
			case "same child":
				winner, err := local.SplitTask(owner, input)
				require(t, err)
				assertEqual(t, winner.ParentID, parent.ID)
			}
			unblock()
			assertError(t, <-done, ErrConflict)
			graph, err := local.GetTaskRelationships(owner, parent.ID)
			require(t, err)
			child, err := local.GetTask(owner, input.ChildID)
			if race == "same child" {
				require(t, err)
				assertEqual(t, graph.ChildIDs, []TaskID{input.ChildID})
				replayed, err := local.SplitTask(owner, input)
				require(t, err)
				assertEqual(t, replayed.Task, child)
				events, err := db.Events(0, 100)
				require(t, err)
				count := 0
				for _, event := range events {
					var e AuditEvent
					require(t, json.Unmarshal(event.Data, &e))
					if e.Kind == "task.split_created" {
						count++
					}
				}
				assertEqual(t, count, 1)
				return
			}
			assertError(t, err, ErrNotFound)
			for _, id := range graph.ChildIDs {
				if id == input.ChildID {
					t.Fatal("failed split left a graph edge")
				}
			}
		})
	}
}

func TestSplitRejectsUnavailableSubjectsAndGraphOverflow(t *testing.T) {
	local, db, artifacts, owner, parent := workflowFixture(t)
	input := SplitInput{ChildID: taskID(800), Scope: "Original child scope", SplitOrigin: SplitOrigin{
		ParentID: parent.ID, ParentRevision: parent.Revision, SharedPlan: planArtifact(t, artifacts, parent),
		Title: "Independent implementation", Actor: "Human planner",
	}}
	_, err := local.SplitTask("invalid", input)
	assertError(t, err, ErrInvalid)
	_, err = local.SplitTask(owner, input)
	assertError(t, err, ErrTransition)
	foreign := input
	foreign.ParentID = taskID(801)
	_, err = local.SplitTask(owner, foreign)
	assertError(t, err, ErrNotFound)
	parent = shape(t, local, parent)
	input.ParentRevision = parent.Revision
	ns, key := taskNamespace(owner), string(input.ChildID)
	replaceEligibilityRow(t, db, ns, key, []byte("invalid task"))
	_, err = local.SplitTask(owner, input)
	assertError(t, err, store.ErrCorrupt)
	eraseHandoffRow(t, db, ns, key)

	graph, _, err := local.readTaskGraph(owner)
	require(t, err)
	graph.Generations = map[TaskID]uint64{parent.ID: 0}
	writeHandoffGraph(t, db, graph)
	_, err = local.SplitTask(owner, input)
	assertError(t, err, store.ErrCorrupt)
	graph.Generations[parent.ID] = math.MaxUint64
	writeHandoffGraph(t, db, graph)
	_, err = local.SplitTask(owner, input)
	assertError(t, err, ErrConflict)
	another := createTask(t, local, owner)
	assertError(t, local.AttachTask(owner, another.ID, parent.ID), ErrConflict)
	assertError(t, local.AddDependency(owner, parent.ID, another.ID), ErrConflict)

	ns = artifactVersionNamespace(owner, parent.ID, input.SharedPlan.ArtifactID)
	eraseHandoffRow(t, db, ns, versionKey(input.SharedPlan.Version))
	_, err = local.SplitTask(owner, input)
	assertError(t, err, store.ErrCorrupt)
	eraseHandoffRow(t, db, historyNamespace("artifacts", owner, parent.ID), string(input.SharedPlan.ArtifactID))
	_, err = local.SplitTask(owner, input)
	assertError(t, err, ErrNotFound)
	_, err = local.GetTask(owner, input.ChildID)
	assertError(t, err, ErrNotFound)
}

func TestReviewedHandoffGatesBuildAndRepairButKeepsHistory(t *testing.T) {
	local, db, artifacts, source, commit, parent := repositoryHandoffFixture(t)
	owner := source.ProjectID
	shared := planArtifact(t, artifacts, parent)
	child := splitHandoffFixture(t, local, parent, shared)
	plan := planArtifact(t, artifacts, child)
	review := releaseReviewFixture(t, local, child, commit, plan)
	queued, release, err := local.RecordHumanDecisionWithSource(owner, child.ID, child.Revision, review, source)
	require(t, err)
	assertEqual(t, release.ReviewedRevision, uint64(1))
	assertEqual(t, release.ReachesFirstResult(queued), true)
	_, err = local.EnableProjectExecution(owner, 0, "operator")
	require(t, err)

	edited, err := local.UpdateTask(owner, child.ID, queued.Revision, TaskDraft{Title: "Later title", Description: "Mutable context only"})
	require(t, err)
	assertEqual(t, edited.OriginalReport, child.OriginalReport)
	other := createTask(t, local, owner)
	require(t, local.AddDependency(owner, other.ID, child.ID))
	inspector := local.Eligibility(nil)
	expectEligibility(t, inspector, edited, EligibilityReady)
	ledger := local.Reservations(reservationSettings(t, ""))
	claim := expectAdmission(t, ledger, edited, nil)
	run, err := local.BindRun(owner, claim.ID, claim.Revision)
	require(t, err)
	require(t, local.DetachTask(owner, child.ID, parent.ID))
	require(t, local.AttachTask(owner, child.ID, parent.ID))
	_, _, err = local.RecordLaunchIntent(owner, run.ID, run.Revision, nil)
	assertError(t, err, ErrConflict)
	expectEligibility(t, inspector, edited, EligibilityReserved)
	_, err = ledger.Release(owner, claim.ID, claim.Revision, "operator")
	require(t, err)
	expectEligibility(t, inspector, edited, EligibilityGraphSuperseded)
	_, err = local.TransitionTask(owner, edited.ID, edited.Revision, StartBuild, edited.PR)
	assertError(t, err, ErrConflict)

	wait, _ := decide(t, local, edited, ReturnToShaping, plan)
	wait = advance(t, local, wait, StartShaping, wait.PR)
	wait = advance(t, local, wait, AwaitShapingDecision, wait.PR)
	review = releaseReviewFixture(t, local, wait, commit, plan)
	queued, release2, err := local.RecordHumanDecisionWithSource(owner, child.ID, wait.Revision, review, source)
	require(t, err)
	started := advance(t, local, queued, StartBuild, queued.PR)
	failed := advance(t, local, started, ReportBuildFailure, started.PR)
	repaired, repair := decide(t, local, failed, Repair, plan)
	assertEqual(t, repair.Handoff, release2.Handoff)
	assertEqual(t, repair.ReachableAfter(release2), true)
	_, err = local.ListTaskDecisions(owner, child.ID, PageRequest{})
	require(t, err)
	started = advance(t, local, repaired, StartBuild, repaired.PR)
	failed = advance(t, local, started, ReportBuildFailure, started.PR)
	prerequisite := createTask(t, local, owner)
	require(t, local.AddDependency(owner, child.ID, prerequisite.ID))
	_, _, err = local.RecordHumanDecision(owner, failed.ID, failed.Revision, DecisionInput{Action: Repair, Actor: "operator", Plan: plan})
	assertError(t, err, ErrConflict)

	preserved, err := local.GetTaskDecision(owner, child.ID, 1)
	require(t, err)
	assertEqual(t, preserved, release)
	// Handoff reads validate repository binding and the pinned shared plan even
	// after graph or task edits. These corruption probes must leave no usable decision.
	sharedNS, sharedKey := artifactVersionNamespace(owner, parent.ID, shared.ArtifactID), versionKey(shared.Version)
	rawShared, err := db.Get(sharedNS, sharedKey)
	require(t, err)
	eraseHandoffRow(t, db, sharedNS, sharedKey)
	_, err = local.GetTaskDecision(owner, child.ID, 1)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, sharedNS, sharedKey, rawShared)
	eraseHandoffRow(t, db, projectRepositoryNamespace, string(owner))
	_, err = local.GetTaskDecision(owner, child.ID, 1)
	assertError(t, err, store.ErrCorrupt)
}

func TestReleaseFencesConcurrentGraphChange(t *testing.T) {
	local, db, artifacts, source, commit, task := repositoryHandoffFixture(t)
	plan := planArtifact(t, artifacts, task)
	input := releaseReviewFixture(t, local, task, commit, plan)
	graphOnly := input
	graphOnly.Review.SourceCommit = ""
	_, _, err := local.RecordHumanDecision(task.ProjectID, task.ID, task.Revision, graphOnly)
	assertError(t, err, ErrInvalid)
	entered, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	contender := NewLocal(db, func() time.Time {
		close(entered)
		<-resume
		return fixtureTime
	})
	result := make(chan error, 1)
	go func() {
		_, _, err := contender.RecordHumanDecisionWithSource(task.ProjectID, task.ID, task.Revision, input, source)
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("release never reached the commit boundary")
	}
	peer := createTask(t, local, task.ProjectID)
	require(t, local.AddDependency(task.ProjectID, task.ID, peer.ID))
	unblock()
	assertError(t, <-result, ErrConflict)
	prior, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, prior, task)
	history, err := local.ListTaskDecisions(task.ProjectID, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(history.Items), 0)
}

func TestHandoffRejectsDamagedReviewedRecordsWithoutPublishing(t *testing.T) {
	local, db, artifacts, source, commit, parent := repositoryHandoffFixture(t)
	owner, key := source.ProjectID, string(source.ProjectID)
	shared := planArtifact(t, artifacts, parent)
	child := splitHandoffFixture(t, local, parent, shared)
	plan := planArtifact(t, artifacts, child)
	review := releaseReviewFixture(t, local, child, commit, plan)
	for _, row := range []struct{ namespace, key string }{
		{projectRepositoryNamespace, key},
		{relationshipNamespace, key},
		{historyNamespace("artifacts", owner, parent.ID), string(shared.ArtifactID)},
		{artifactVersionNamespace(owner, parent.ID, shared.ArtifactID), versionKey(shared.Version)},
	} {
		old, err := db.Get(row.namespace, row.key)
		require(t, err)
		replaceEligibilityRow(t, db, row.namespace, row.key, []byte("damaged review subject"))
		_, _, err = local.RecordHumanDecisionWithSource(owner, child.ID, child.Revision, review, source)
		assertError(t, err, store.ErrCorrupt)
		replaceEligibilityRow(t, db, row.namespace, row.key, old)
	}
	queued, decision, err := local.RecordHumanDecisionWithSource(owner, child.ID, child.Revision, review, source)
	require(t, err)
	graph, err := db.Get(relationshipNamespace, key)
	require(t, err)
	replaceEligibilityRow(t, db, relationshipNamespace, key, []byte("damaged relationships"))
	_, err = local.TransitionTask(owner, child.ID, queued.Revision, StartBuild, queued.PR)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, db, relationshipNamespace, key, graph)
	started := advance(t, local, queued, StartBuild, queued.PR)
	failed := advance(t, local, started, ReportBuildFailure, started.PR)
	namespace, version := decisionNamespace(owner, child.ID), versionKey(decision.Version)
	eraseHandoffRow(t, db, namespace, version)
	_, _, err = local.RecordHumanDecision(owner, failed.ID, failed.Revision, DecisionInput{Action: Repair, Actor: "operator", Plan: plan})
	assertError(t, err, store.ErrCorrupt)
	got, err := local.GetTask(owner, failed.ID)
	require(t, err)
	assertEqual(t, got, failed)
}

func repositoryHandoffFixture(t *testing.T) (*Local, *store.Store, *Artifacts, ProjectRepository, string, Task) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "source")
	identity := onboardingGitSource(t, repo)
	handoffGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture", "--allow-empty")
	db := openFixture(t, filepath.Join(root, "fixture.db"))
	local := NewLocal(db, func() time.Time { return fixtureTime })
	createProject(t, local, identity.ID)
	source, err := local.EnsureProjectRepository(identity)
	require(t, err)
	artifacts, err := OpenArtifacts(local, root)
	require(t, err)
	return local, db, artifacts, source, handoffGit(t, repo, "rev-parse", "HEAD"), shape(t, local, createTask(t, local, identity.ID))
}

func handoffGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = repo
	cmd.Env = project.GitEnvironment(cmd.Environ())
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Git fixture %v: %v (%s)", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func splitHandoffFixture(t *testing.T, local *Local, parent Task, plan PlanVersion) Task {
	t.Helper()
	receipt, err := local.SplitTask(parent.ProjectID, SplitInput{ChildID: taskID(800), Scope: "Child scope",
		SplitOrigin: SplitOrigin{ParentID: parent.ID, ParentRevision: parent.Revision, SharedPlan: plan, Title: "Child", Actor: "Human planner"}})
	require(t, err)
	return receipt.Task
}

func releaseReviewFixture(t *testing.T, local *Local, task Task, commit string, plan PlanVersion) DecisionInput {
	t.Helper()
	graph, generation, err := local.GetReviewedTaskRelationships(task.ProjectID, task.ID)
	require(t, err)
	return DecisionInput{Action: Release, Actor: "Reviewer", Plan: plan, PR: task.PR,
		Review: ReleaseReview{SourceCommit: commit, GraphRevision: graph.ReviewRevision(task.ProjectID, task.ID, generation)}}
}

func writeHandoffGraph(t *testing.T, db *store.Store, graph taskGraph) {
	t.Helper()
	raw, err := json.Marshal(graph)
	require(t, err)
	replaceEligibilityRow(t, db, relationshipNamespace, string(graph.ProjectID), raw)
}

func eraseHandoffRow(t *testing.T, db *store.Store, namespace, key string) {
	t.Helper()
	require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Delete: true}}, []store.NewEvent{{Namespace: "fixture.handoff"}}))
}

func TestSplitOriginDoesNotMakeLegacyCausalHistoryReachable(t *testing.T) {
	local, _, artifacts, source, commit, parent := repositoryHandoffFixture(t)
	shared := planArtifact(t, artifacts, parent)
	child := splitHandoffFixture(t, local, parent, shared)
	invalid := child
	invalid.Status = StatusRunning
	if invalid.Valid() {
		t.Fatal("a split-origin task cannot start in an executing state")
	}
	input := releaseReviewFixture(t, local, child, commit, planArtifact(t, artifacts, child))
	released, decision, err := local.RecordHumanDecisionWithSource(child.ProjectID, child.ID, child.Revision, input, source)
	require(t, err)
	legacy := released
	legacy.Split = SplitOrigin{}
	if decision.ReachesResult(legacy) {
		t.Fatal("split decision accepted an ordinary Backlog origin")
	}
	decision.SplitChild = false
	if decision.Valid() {
		t.Fatal("legacy decision somehow fits a one-revision shaping history")
	}
	decision.SplitChild = true
	decision.Handoff.PrerequisiteIDs = []TaskID{child.ID}
	if decision.Valid() {
		t.Fatal("implementation handoff accepted a self-dependency")
	}
	decision.Handoff.PrerequisiteIDs = nil
	if decision.Valid() {
		t.Fatal("implementation handoff accepted missing prerequisites")
	}
	if _, _, err := local.RecordHumanDecision(child.ProjectID, child.ID, child.Revision, input); !errors.Is(err, ErrConflict) {
		t.Fatalf("relaying an already used review changed the result: %v", err)
	}
}

func TestSplitOriginMustAgreeWithItsPublication(t *testing.T) {
	local, db, artifacts, source, commit, parent := repositoryHandoffFixture(t)
	owner := source.ProjectID
	child := splitHandoffFixture(t, local, parent, planArtifact(t, artifacts, parent))
	intent := SplitInput{ChildID: child.ID, Scope: child.OriginalReport, SplitOrigin: child.Split}
	// The immutable split publication belongs to the child, independent of its live parent.
	splitNS, key := "tracking.splits."+string(owner), string(child.ID)
	splitRow, err := json.Marshal(intent)
	require(t, err)
	taskRow, err := db.Get(taskNamespace(owner), key)
	require(t, err)
	plan := planArtifact(t, artifacts, child)
	release := releaseReviewFixture(t, local, child, commit, plan)
	child, decision, err := local.RecordHumanDecisionWithSource(owner, child.ID, child.Revision, release, source)
	require(t, err)
	other := createTask(t, local, owner)
	require(t, local.ReparentTask(owner, child.ID, parent.ID, other.ID))
	child, err = local.UpdateTask(owner, child.ID, child.Revision, TaskDraft{Title: "Updated", Description: "New context"})
	require(t, err)
	replayed, err := local.SplitTask(owner, intent)
	require(t, err)
	assertEqual(t, replayed, SplitReceipt{Task: child, ParentID: other.ID})
	require(t, local.DetachTask(owner, child.ID, other.ID))
	replayed, err = local.SplitTask(owner, intent)
	require(t, err)
	assertEqual(t, replayed, SplitReceipt{Task: child})
	_, err = local.GetTaskDecision(owner, child.ID, decision.Version)
	require(t, err)
	current, err := db.Get(taskNamespace(owner), key)
	require(t, err)
	enableEligibilityProject(t, local, owner)

	for _, fault := range []struct {
		name, namespace string
		raw, restore    []byte
	}{
		{"missing publication", splitNS, nil, splitRow},
		{"invalid publication", splitNS, []byte("invalid"), splitRow},
		{"orphaned publication", taskNamespace(owner), nil, current},
		{"erased task origin", taskNamespace(owner), clearSplitOrigin(t, taskRow), current},
	} {
		t.Run(fault.name, func(t *testing.T) {
			replaceEligibilityRow(t, db, fault.namespace, key, fault.raw)
			defer replaceEligibilityRow(t, db, fault.namespace, key, fault.restore)
			_, err := local.GetTask(owner, child.ID)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.SplitTask(owner, intent)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.GetTaskDecision(owner, child.ID, decision.Version)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.Eligibility(nil).InspectTask(owner, child.ID)
			assertError(t, err, store.ErrCorrupt)
			_, _, err = local.Reservations(reservationSettings(t, "")).SelectAndReserve(owner, nil)
			assertError(t, err, store.ErrCorrupt)
			if fault.name != "orphaned publication" {
				_, err = local.ListTasks(owner, PageRequest{})
				assertError(t, err, store.ErrCorrupt)
			}
		})
	}
	t.Run("admission checks publications outside the graph", func(t *testing.T) {
		ordinary := createTask(t, local, owner)
		orphan := intent
		orphan.ChildID = ordinary.ID
		row, err := json.Marshal(orphan)
		require(t, err)
		replaceEligibilityRow(t, db, splitNS, string(ordinary.ID), row)
		_, _, err = local.Reservations(reservationSettings(t, "")).SelectAndReserve(owner, nil)
		assertError(t, err, store.ErrCorrupt)
	})
}

func clearSplitOrigin(t *testing.T, row []byte) []byte {
	t.Helper()
	var task Task
	require(t, json.Unmarshal(row, &task))
	task.Split = SplitOrigin{}
	row, err := json.Marshal(task)
	require(t, err)
	return row
}

func TestLegacyReleaseCannotStartBuildAfterASplitChildAttaches(t *testing.T) {
	local, _, artifacts, owner, sharedParent := workflowFixture(t)
	sharedParent = shape(t, local, sharedParent)
	shared := planArtifact(t, artifacts, sharedParent)
	child := splitHandoffFixture(t, local, sharedParent, shared)
	_, _, err := local.RecordHumanDecision(owner, sharedParent.ID, sharedParent.Revision, DecisionInput{Action: Release, Actor: "Reviewer", Plan: shared})
	assertError(t, err, ErrTransition)
	parent, err := local.GetTask(owner, sharedParent.ID)
	require(t, err)
	assertEqual(t, parent, sharedParent)
	history, err := local.ListTaskDecisions(owner, parent.ID, PageRequest{})
	require(t, err)
	assertEqual(t, len(history.Items), 0)
	legacy := shape(t, local, createTask(t, local, owner))
	plan := planArtifact(t, artifacts, legacy)
	queued, decision := decide(t, local, legacy, Release, plan)
	require(t, local.ReparentTask(owner, child.ID, sharedParent.ID, legacy.ID))
	_, err = local.TransitionTask(owner, queued.ID, queued.Revision, StartBuild, queued.PR)
	assertError(t, err, ErrTransition)
	got, err := local.GetTask(owner, queued.ID)
	require(t, err)
	assertEqual(t, got, queued)
	preserved, err := local.GetTaskDecision(owner, queued.ID, decision.Version)
	require(t, err)
	assertEqual(t, preserved, decision)
}

func TestCarriedBuildSourceRequiresItsOriginalReleaseAcrossQARetry(t *testing.T) {
	local, db, artifacts, source, commit, task := repositoryHandoffFixture(t)
	owner := source.ProjectID
	plan := planArtifact(t, artifacts, task)
	input := releaseReviewFixture(t, local, task, commit, plan)
	queued, released, err := local.RecordHumanDecisionWithSource(owner, task.ID, task.Revision, input, source)
	require(t, err)
	started := advance(t, local, queued, StartBuild, queued.PR)
	inQA := advance(t, local, started, ReportBuildReady, PRRevision{Identity: "repo#42", Revision: "head-a"})
	failed := advance(t, local, advance(t, local, inQA, StartQA, inQA.PR), ReportQAFindings, inQA.PR)
	retrying, retry := decide(t, local, failed, RetryQA, plan)
	failed = advance(t, local, advance(t, local, retrying, StartQA, retrying.PR), ReportQAFindings, retrying.PR)
	repaired, repair := decide(t, local, failed, Repair, plan)
	enableEligibilityProject(t, local, owner)
	expectEligibility(t, local.Eligibility(nil), repaired, EligibilityReady)
	ns := decisionNamespace(owner, task.ID)
	write := func(t *testing.T, d HumanDecision) {
		t.Helper()
		raw, err := json.Marshal(d)
		require(t, err)
		replaceEligibilityRow(t, db, ns, versionKey(d.Version), raw)
	}
	expectDenied := func(t *testing.T, version uint64) {
		t.Helper()
		_, err := local.GetTaskDecision(owner, task.ID, version)
		assertError(t, err, store.ErrCorrupt)
		_, err = local.ListTaskDecisions(owner, task.ID, PageRequest{})
		assertError(t, err, store.ErrCorrupt)
		_, err = local.Eligibility(nil).InspectTask(owner, task.ID)
		assertError(t, err, store.ErrCorrupt)
		claim, selected, err := local.Reservations(reservationSettings(t, "")).SelectAndReserve(owner, nil)
		assertError(t, err, store.ErrCorrupt)
		assertEqual(t, selected, false)
		assertEqual(t, claim, Reservation{})
	}
	damagedRetry, damagedRepair := retry, repair
	changed := *repair.Handoff
	repo := filepath.Dir(source.CommonDir)
	handoffGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "new review starting point", "--allow-empty")
	changed.SourceCommit = handoffGit(t, repo, "rev-parse", "HEAD")
	if changed.SourceCommit == commit {
		t.Fatal("fixture did not produce a new source")
	}
	damagedRetry.Handoff, damagedRepair.Handoff = &changed, &changed
	t.Run("two matching carriers cannot replace the release", func(t *testing.T) {
		write(t, damagedRetry)
		write(t, damagedRepair)
		defer write(t, retry)
		defer write(t, repair)
		expectDenied(t, repair.Version)
	})
	t.Run("omission cannot fall back to a legacy release", func(t *testing.T) {
		omitted := repair
		omitted.Handoff = nil
		write(t, omitted)
		defer write(t, repair)
		expectDenied(t, repair.Version)
	})
	t.Run("the release must still exist", func(t *testing.T) {
		eraseHandoffRow(t, db, ns, versionKey(released.Version))
		defer write(t, released)
		expectDenied(t, repair.Version)
	})

	reshaping, _ := decide(t, local, repaired, ReturnToShaping, plan)
	waiting := advance(t, local, advance(t, local, reshaping, StartShaping, reshaping.PR), AwaitShapingDecision, reshaping.PR)
	input = releaseReviewFixture(t, local, waiting, changed.SourceCommit, plan)
	queued, rereleased, err := local.RecordHumanDecisionWithSource(owner, task.ID, waiting.Revision, input, source)
	require(t, err)
	started = advance(t, local, queued, StartBuild, queued.PR)
	failed = advance(t, local, started, ReportBuildFailure, started.PR)
	repaired, repair = decide(t, local, failed, Repair, plan)
	assertEqual(t, repair.Handoff.SourceCommit, rereleased.Handoff.SourceCommit)
	assertEqual(t, repair.Handoff.SourceCommit, changed.SourceCommit)
	expectEligibility(t, local.Eligibility(nil), repaired, EligibilityReady)
}

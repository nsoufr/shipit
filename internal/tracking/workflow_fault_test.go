package tracking

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestWorkflowRejectsInvalidRequestsAndRetainsTask(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	missing := taskID(123)
	validPR := PRRevision{Identity: "repo#7", Revision: "head"}

	_, err := local.CreateExternalReview(owner, NewTask{Title: "External task"}, PRRevision{})
	assertError(t, err, ErrInvalid)
	_, err = local.CreateExternalReview(owner, NewTask{}, validPR)
	assertError(t, err, ErrInvalid)
	_, err = local.CreateExternalReview(projectID(2), NewTask{Title: "External task"}, validPR)
	assertError(t, err, ErrNotFound)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, WorkflowStep("guess"), PRRevision{})
	assertError(t, err, ErrInvalid)
	_, err = local.TransitionTask(owner, task.ID, 0, QueueShaping, PRRevision{})
	assertError(t, err, ErrInvalid)
	_, err = local.TransitionTask(owner, missing, task.Revision, QueueShaping, PRRevision{})
	assertError(t, err, ErrNotFound)
	_, err = local.UpdatePRRevision(owner, task.ID, task.Revision, PRRevision{Identity: "repo #7", Revision: "head"})
	assertError(t, err, ErrInvalid)
	_, err = local.UpdatePRRevision(owner, task.ID, task.Revision, validPR)
	assertError(t, err, ErrTransition)
	_, err = local.UpdatePRRevision(owner, missing, task.Revision, validPR)
	assertError(t, err, ErrNotFound)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "  "})
	assertError(t, err, ErrInvalid)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: DecisionAction("approve"), Actor: "reviewer"})
	assertError(t, err, ErrInvalid)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Release, Actor: "reviewer"})
	assertError(t, err, ErrTransition)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: RetryQA, Actor: "reviewer"})
	assertError(t, err, ErrTransition)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "reviewer", Plan: PlanVersion{Version: 1}})
	assertError(t, err, ErrInvalid)
	unplanned := planArtifact(t, artifacts, task)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "reviewer", Plan: unplanned})
	assertError(t, err, ErrConflict)

	task = shape(t, local, task)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision-1, DecisionInput{Action: Release, Actor: "reviewer", Plan: unplanned})
	assertError(t, err, ErrConflict)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Release, Actor: "reviewer"})
	assertError(t, err, ErrInvalid)
	task, _ = decide(t, local, task, Release, unplanned)
	task = advance(t, local, task, StartBuild, PRRevision{})
	_, err = local.TransitionTask(owner, task.ID, task.Revision, ReportBuildReady, PRRevision{})
	assertError(t, err, ErrInvalid)
	task = advance(t, local, task, ReportBuildFailure, PRRevision{})
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Repair, Actor: "reviewer"})
	assertError(t, err, ErrConflict)
	task, _ = decide(t, local, task, Stop, unplanned)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "reviewer", Plan: unplanned})
	assertError(t, err, ErrTransition)

	got, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, task)
	events, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, len(events), 10)
}

func TestWorkflowDecisionAndArtifactCAS(t *testing.T) {
	for _, step := range []string{"release", "start", "outcome", "task edit"} {
		t.Run(step, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			if step == "start" || step == "outcome" {
				task, _ = decide(t, local, task, Release, plan)
			}
			if step == "outcome" {
				task = advance(t, local, task, StartBuild, task.PR)
			}
			first, err := db.Events(0, 100)
			require(t, err)

			started, resume := make(chan struct{}), make(chan struct{})
			var release sync.Once
			unblock := func() { release.Do(func() { close(resume) }) }
			t.Cleanup(unblock)
			waiting := NewLocal(db, func() time.Time {
				close(started)
				<-resume
				return fixtureTime
			})
			result := make(chan error, 1)
			go func() {
				var err error
				switch step {
				case "release", "task edit":
					_, _, err = waiting.RecordHumanDecision(owner, task.ID, task.Revision,
						DecisionInput{Action: Release, Actor: "reviewer", Plan: plan})
				case "start":
					_, err = waiting.TransitionTask(owner, task.ID, task.Revision, StartBuild, task.PR)
				case "outcome":
					_, err = waiting.TransitionTask(owner, task.ID, task.Revision, ReportBuildReady,
						PRRevision{Identity: "repo#7", Revision: "head"})
				}
				result <- err
			}()
			select {
			case <-started:
			case err := <-result:
				t.Fatalf("operation returned before entering the commit window: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("operation did not reach the commit window")
			}
			expected := task
			if step == "task edit" {
				expected, err = local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Concurrent edit"})
			} else {
				_, err = artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Superseding plan"}, strings.NewReader("v2"))
			}
			require(t, err)
			unblock()
			assertError(t, <-result, ErrConflict)

			after, err := db.Events(0, 100)
			require(t, err)
			assertEqual(t, len(after), len(first)+1)
			got, err := local.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, got, expected)
			decisions, err := local.ListTaskDecisions(owner, task.ID, PageRequest{})
			require(t, err)
			assertEqual(t, len(decisions.Items), int(task.DecisionVersion))
		})
	}
}

func TestWorkflowConcurrentReleaseAndStopCommitOnce(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	before, err := db.Events(0, 100)
	require(t, err)

	started := make(chan struct{}, 2)
	resume := make(chan struct{})
	var releaseWait sync.Once
	unblock := func() { releaseWait.Do(func() { close(resume) }) }
	t.Cleanup(unblock)
	waiting := NewLocal(db, func() time.Time {
		started <- struct{}{}
		<-resume
		return fixtureTime
	})
	type result struct {
		task     Task
		decision HumanDecision
		err      error
	}
	results := make(chan result, 2)
	for _, draft := range []DecisionInput{{Action: Release, Actor: "release reviewer", Plan: plan}, {Action: Stop, Actor: "stop reviewer"}} {
		go func() {
			got, decision, err := waiting.RecordHumanDecision(owner, task.ID, task.Revision, draft)
			results <- result{got, decision, err}
		}()
	}
	for range 2 {
		select {
		case <-started:
		case result := <-results:
			t.Fatalf("decision returned before the concurrent write: %v", result.err)
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent decision did not reach the commit window")
		}
	}
	unblock()
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	require(t, first.err)
	assertError(t, second.err, ErrConflict)
	assertEqual(t, second.decision, HumanDecision{})
	got, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, first.task)
	decisions, err := local.ListTaskDecisions(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, decisions.Items, []HumanDecision{first.decision})
	after, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, len(after), len(before)+1)
}

func TestWorkflowLegacyAndMalformedRecords(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	namespace, key := taskNamespace(owner), string(task.ID)
	raw, err := db.Get(namespace, key)
	require(t, err)
	legacy := bytes.Replace(raw, []byte(`,"phase":"backlog","status":"queued"`), nil, 1)
	if bytes.Equal(legacy, raw) {
		t.Fatal("workflow fields were absent from a new task")
	}
	write := func(raw []byte) {
		t.Helper()
		require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: raw}}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	write(legacy)
	got, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, task)
	page, err := local.ListTasks(owner, PageRequest{})
	require(t, err)
	assertEqual(t, page.Items, []Task{task})
	stillLegacy, err := db.Get(namespace, key)
	require(t, err)
	assertEqual(t, stillLegacy, legacy)
	task, err = local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "New title", Description: "Edited"})
	require(t, err)
	assertEqual(t, task.OriginalReport, "Original report")
	raw, err = db.Get(namespace, key)
	require(t, err)

	for _, replacement := range []string{
		`"status":"queued"`, `"phase":"backlog"`, `"phase":null,"status":null`,
		`"phase":0,"status":"queued"`, `"phase":"backlog","status":false`,
		`"phase":"backlog","status":"running"`, `"phase":"tad","status":"complete"`,
		`"phase":"qa","status":"queued"`, `"phase":"ship","status":"waiting_for_user"`,
		`"phase":"build","status":"queued"`, `"phase":"qa","status":"queued","external_review":true`,
		`"phase":"backlog","status":"queued","external_review":true`, `"phase":"backlog","status":"blocked"`,
		`"phase":"backlog","status":"queued","build_decision_version":1`, `"decision_version":1`, `"phase":"backlog","status":"queued","plan":{"version":1}`,
	} {
		t.Run(replacement, func(t *testing.T) {
			malformed := bytes.Replace(raw, []byte(`"phase":"backlog","status":"queued"`), []byte(replacement), 1)
			if bytes.Equal(malformed, raw) {
				t.Fatal("the task edit did not persist workflow fields")
			}
			write(malformed)
			_, err := local.GetTask(owner, task.ID)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.TransitionTask(owner, task.ID, task.Revision, QueueShaping, PRRevision{})
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestWorkflowDecisionHistoryBoundsAndDamagedRows(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	_, err := local.GetTaskDecision(owner, task.ID, 0)
	assertError(t, err, ErrInvalid)
	_, err = local.GetTaskDecision(owner, task.ID, 1)
	assertError(t, err, ErrNotFound)
	_, err = local.GetTaskDecision(owner, taskID(123), 1)
	assertError(t, err, ErrNotFound)
	_, err = local.ListTaskDecisions(owner, taskID(123), PageRequest{})
	assertError(t, err, ErrNotFound)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, decision := decide(t, local, task, Release, plan)
	scope := decisionNamespace(owner, task.ID)
	storeDecision := func(version uint64, value []byte) {
		t.Helper()
		require(t, db.Write([]store.Change{{Namespace: scope, Key: versionKey(version), Value: value, Delete: value == nil}}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	outside := decision
	outside.Version = 2
	raw, err := json.Marshal(outside)
	require(t, err)
	storeDecision(outside.Version, raw)
	page, err := local.ListTaskDecisions(owner, task.ID, PageRequest{})
	require(t, err)
	assertEqual(t, page.Items, []HumanDecision{decision})
	_, err = local.GetTaskDecision(owner, task.ID, outside.Version)
	assertError(t, err, ErrNotFound)

	storeDecision(1, nil)
	_, err = local.GetTaskDecision(owner, task.ID, 1)
	assertError(t, err, store.ErrCorrupt)
	_, err = local.ListTaskDecisions(owner, task.ID, PageRequest{})
	assertError(t, err, store.ErrCorrupt)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, StartBuild, PRRevision{})
	assertError(t, err, store.ErrCorrupt)
	storeDecision(1, []byte("{}"))
	_, err = local.ListTaskDecisions(owner, task.ID, PageRequest{})
	assertError(t, err, store.ErrCorrupt)
	missingPlan := decision
	missingPlan.Plan = PlanVersion{}
	raw, err = json.Marshal(missingPlan)
	require(t, err)
	storeDecision(1, raw)
	_, err = local.GetTaskDecision(owner, task.ID, 1)
	assertError(t, err, store.ErrCorrupt)
	outside.Version, outside.Action = 1, Stop
	raw, err = json.Marshal(outside)
	require(t, err)
	storeDecision(1, raw)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, StartBuild, PRRevision{})
	assertError(t, err, store.ErrCorrupt)
}

func TestWorkflowDecisionHistoryRejectsImpossibleSubjects(t *testing.T) {
	for _, name := range []string{"current reviewed revision", "future reviewed revision", "withdrawal without plan"} {
		t.Run(name, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, release := decide(t, local, task, Release, plan)
			decision := release
			request := PageRequest{Limit: 1}
			switch name {
			case "current reviewed revision":
				decision.ReviewedRevision = task.Revision
			case "future reviewed revision":
				decision.ReviewedRevision = task.Revision + 100
			case "withdrawal without plan":
				task, decision = decide(t, local, task, ReturnToShaping, plan)
				first, err := local.ListTaskDecisions(owner, task.ID, request)
				require(t, err)
				assertEqual(t, first.Items, []HumanDecision{release})
				request.Cursor = first.NextCursor
				decision.Plan = PlanVersion{}
			}
			namespace, key := decisionNamespace(owner, task.ID), versionKey(decision.Version)
			raw, err := json.Marshal(decision)
			require(t, err)
			require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: raw}}, []store.NewEvent{{Namespace: "fixture"}}))
			before, err := db.Events(0, 100)
			require(t, err)

			if got, err := local.GetTaskDecision(owner, task.ID, decision.Version); !errors.Is(err, store.ErrCorrupt) || got != (HumanDecision{}) {
				t.Errorf("exact history returned %+v, %v; want no decision and %v", got, err, store.ErrCorrupt)
			}
			if page, err := local.ListTaskDecisions(owner, task.ID, request); !errors.Is(err, store.ErrCorrupt) || len(page.Items) != 0 || page.NextCursor != "" {
				t.Errorf("paged history returned %+v, %v; want no page and %v", page, err, store.ErrCorrupt)
			}
			if task.Phase == PhaseBuild {
				_, err := local.TransitionTask(owner, task.ID, task.Revision, StartBuild, task.PR)
				assertError(t, err, store.ErrCorrupt)
			} else {
				got, err := local.GetTaskDecision(owner, task.ID, release.Version)
				require(t, err)
				assertEqual(t, got, release)
			}
			got, err := local.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, got, task)
			stored, err := db.Get(namespace, key)
			require(t, err)
			assertEqual(t, stored, raw)
			after, err := db.Events(0, 100)
			require(t, err)
			assertEqual(t, after, before)
		})
	}
}

func TestWorkflowPlanConditionsRejectDamagedArtifact(t *testing.T) {
	for _, damage := range []struct {
		name string
		raw  []byte
	}{
		{"missing row", nil},
		{"invalid row", []byte("{}")},
	} {
		t.Run(damage.name, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			require(t, db.Write([]store.Change{{
				Namespace: artifactVersionNamespace(owner, task.ID, plan.ArtifactID), Key: versionKey(plan.Version),
				Value: damage.raw, Delete: damage.raw == nil,
			}}, []store.NewEvent{{Namespace: "fixture"}}))
			_, _, err := local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Release, Actor: "reviewer", Plan: plan})
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestWorkflowWithdrawalRejectsDamagedPinnedPlan(t *testing.T) {
	for _, action := range []DecisionAction{Stop, ReturnToShaping} {
		for _, damage := range []string{"missing version", "invalid version", "missing head", "regressed head"} {
			t.Run(string(action)+"/"+damage, func(t *testing.T) {
				local, db, artifacts, owner, task := workflowFixture(t)
				task = shape(t, local, task)
				plan := planArtifact(t, artifacts, task)
				appendPlan := func() {
					_, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Next version"}, strings.NewReader("Updated plan"))
					require(t, err)
				}
				if damage == "regressed head" {
					appendPlan()
					plan.Version++
				}
				task, release := decide(t, local, task, Release, plan)
				appendPlan()
				latest, err := artifacts.GetArtifactVersion(owner, task.ID, plan.ArtifactID, plan.Version+1)
				require(t, err)
				assertEqual(t, latest.Version, plan.Version+1)

				change := store.Change{Namespace: artifactVersionNamespace(owner, task.ID, plan.ArtifactID), Key: versionKey(plan.Version)}
				switch damage {
				case "missing version":
					change.Delete = true
				case "invalid version":
					change.Value = []byte("{}")
				case "missing head":
					change = store.Change{Namespace: historyNamespace("artifacts", owner, task.ID), Key: string(plan.ArtifactID), Delete: true}
				case "regressed head":
					change = store.Change{Namespace: historyNamespace("artifacts", owner, task.ID), Key: string(plan.ArtifactID), Value: []byte(versionKey(plan.Version - 1))}
				}
				require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
				_, err = local.GetTaskDecision(owner, task.ID, release.Version)
				assertError(t, err, store.ErrCorrupt)
				before, err := db.Events(0, 100)
				require(t, err)
				next, decision, err := local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: action, Actor: "reviewer", Plan: plan})
				assertError(t, err, store.ErrCorrupt)
				assertEqual(t, next, Task{})
				assertEqual(t, decision, HumanDecision{})
				assertWithdrawalUnpublished(t, local, db, task, before)
			})
		}
	}
}

func TestWorkflowWithdrawalProtectsPinnedPlanAtCommit(t *testing.T) {
	for _, edit := range []string{"remove version", "remove head", "append version"} {
		t.Run(edit, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			_, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Next version"}, strings.NewReader("Updated plan"))
			require(t, err)

			started, resume := make(chan struct{}), make(chan struct{})
			var release sync.Once
			unblock := func() { release.Do(func() { close(resume) }) }
			t.Cleanup(unblock)
			waiting := NewLocal(db, func() time.Time {
				close(started)
				<-resume
				return fixtureTime
			})
			result := make(chan error, 1)
			go func() {
				_, _, err := waiting.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: ReturnToShaping, Actor: "reviewer", Plan: plan})
				result <- err
			}()
			select {
			case <-started:
			case err := <-result:
				t.Fatalf("withdrawal returned before entering the commit window: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("withdrawal did not reach the commit window")
			}
			switch edit {
			case "remove version":
				change := store.Change{Namespace: artifactVersionNamespace(owner, task.ID, plan.ArtifactID), Key: versionKey(plan.Version), Delete: true}
				require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
			case "remove head":
				change := store.Change{Namespace: historyNamespace("artifacts", owner, task.ID), Key: string(plan.ArtifactID), Delete: true}
				require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
			case "append version":
				_, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Concurrent append"}, strings.NewReader("Another plan version"))
				require(t, err)
			}
			before, err := db.Events(0, 100)
			require(t, err)
			unblock()
			assertError(t, <-result, ErrConflict)
			assertWithdrawalUnpublished(t, local, db, task, before)
			if edit == "append version" {
				next, decision := decide(t, local, task, ReturnToShaping, plan)
				assertEqual(t, next.Phase, PhaseShaping)
				got, err := local.GetTaskDecision(owner, task.ID, decision.Version)
				require(t, err)
				assertEqual(t, got, decision)
			}
		})
	}
}

func assertWithdrawalUnpublished(t *testing.T, local *Local, db *store.Store, task Task, before []store.Event) {
	t.Helper()
	got, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, got, task)
	row, err := db.Get(decisionNamespace(task.ProjectID, task.ID), versionKey(task.DecisionVersion+1))
	require(t, err)
	assertEqual(t, row, []byte(nil))
	after, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, after, before)
}

func TestWorkflowCommitFailureLeavesDecisionAndAuditUntouched(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	unserializable := NewLocal(db, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
	_, err := unserializable.TransitionTask(owner, task.ID, task.Revision, QueueShaping, PRRevision{})
	assertError(t, err, ErrInvalid)
	_, _, err = unserializable.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "reviewer"})
	assertError(t, err, ErrInvalid)
	ns := decisionNamespace(owner, task.ID)
	occupied := []byte("synthetic occupied decision row")
	require(t, db.Write([]store.Change{{Namespace: ns, Key: versionKey(1), Value: occupied}}, []store.NewEvent{{Namespace: "fixture"}}))
	before, err := db.Events(0, 100)
	require(t, err)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{Action: Stop, Actor: "reviewer"})
	assertError(t, err, ErrConflict)
	got, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, task)
	raw, err := db.Get(ns, versionKey(1))
	require(t, err)
	assertEqual(t, raw, occupied)
	after, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, after, before)
}

func TestWorkflowPRNoOpAndDecisionScope(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	pr := PRRevision{Identity: "repo#7", Revision: "head"}
	task, err := local.CreateExternalReview(owner, NewTask{Title: "External"}, pr)
	require(t, err)
	before, err := db.Events(0, 100)
	require(t, err)
	got, err := local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	assertEqual(t, got, task)
	_, err = local.UpdatePRRevision(owner, task.ID, task.Revision, PRRevision{Identity: "repo#9", Revision: "head"})
	assertError(t, err, ErrConflict)
	after, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, after, before)
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAIncomplete, pr)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, DecisionInput{
		Action: RetryQA, Actor: "reviewer", Plan: PlanVersion{ArtifactID: ArtifactID(taskID(1)), Version: 1}, PR: pr,
	})
	assertError(t, err, ErrConflict)
	task, decision := decide(t, local, task, RetryQA, PlanVersion{})
	other := projectID(2)
	createProject(t, local, other)
	_, err = local.GetTaskDecision(other, task.ID, decision.Version)
	assertError(t, err, ErrNotFound)
	_, err = local.ListTaskDecisions(other, task.ID, PageRequest{})
	assertError(t, err, ErrNotFound)
	got, err = local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, got, task)
}

func TestWorkflowNoNewRevisionAtVersionLimit(t *testing.T) {
	local, db, _, owner, task := workflowFixture(t)
	raw, err := db.Get(taskNamespace(owner), string(task.ID))
	require(t, err)
	exhausted := bytes.Replace(raw, []byte(`"revision":1`), fmt.Appendf(nil, `"revision":%d`, ^uint64(0)), 1)
	require(t, db.Write([]store.Change{{Namespace: taskNamespace(owner), Key: string(task.ID), Value: exhausted}}, []store.NewEvent{{Namespace: "fixture"}}))
	_, err = local.TransitionTask(owner, task.ID, ^uint64(0), QueueShaping, PRRevision{})
	assertError(t, err, ErrConflict)
}

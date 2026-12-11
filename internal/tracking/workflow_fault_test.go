package tracking

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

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
			if task.Phase != PhaseBuild {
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

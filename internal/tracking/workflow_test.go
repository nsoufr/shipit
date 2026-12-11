package tracking

import (
	"encoding/json"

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

func planArtifact(t *testing.T, artifacts *Artifacts, task Task) PlanVersion {
	t.Helper()
	artifact, err := artifacts.CreateArtifact(task.ProjectID, task.ID, ArtifactDraft{Title: "Implementation plan"}, strings.NewReader("Plan v1"))
	require(t, err)
	return PlanVersion{ArtifactID: artifact.ID, Version: artifact.Version}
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

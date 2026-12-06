package trackingsmoke

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTaskWorkflowSmoke(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workflow.db")
	clock := func() time.Time { return time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC) }
	db, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	local := tracking.NewLocal(db, clock)
	var workflow tracking.WorkflowBackend = local
	owner := project.ID(strings.Repeat("a", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Synthetic repository"})
	check(t, err)
	task, err := local.CreateTask(owner, tracking.NewTask{Title: "Fix regression", OriginalReport: "Synthetic observations"})
	check(t, err)
	if task.Phase != tracking.PhaseBacklog || task.Status != tracking.StatusQueued {
		t.Fatalf("new task has unexpected workflow: %+v", task)
	}
	for _, step := range []tracking.WorkflowStep{tracking.QueueShaping, tracking.StartShaping, tracking.AwaitShapingDecision} {
		task, err = workflow.TransitionTask(owner, task.ID, task.Revision, step, tracking.PRRevision{})
		check(t, err)
	}
	artifacts, err := tracking.OpenArtifacts(local, dir)
	check(t, err)
	plan, err := artifacts.CreateArtifact(owner, task.ID, tracking.ArtifactDraft{Title: "Reviewed plan"}, strings.NewReader("Plan revisions are immutable"))
	check(t, err)
	task, released, err := workflow.RecordHumanDecision(owner, task.ID, task.Revision, tracking.DecisionInput{
		Action: tracking.Release, Actor: "fixture-reviewer", Plan: tracking.PlanVersion{ArtifactID: plan.ID, Version: plan.Version},
	})
	check(t, err)
	if task.Phase != tracking.PhaseBuild || task.Status != tracking.StatusQueued || released.Version != 1 {
		t.Fatalf("release did not authorize Build: task %+v, decision %+v", task, released)
	}
	_, err = artifacts.AppendArtifact(owner, task.ID, plan.ID, tracking.ArtifactDraft{Title: "Superseding plan"}, strings.NewReader("Revised plan"))
	check(t, err)
	check(t, db.Close())

	db, err = store.Open(path)
	check(t, err)
	local = tracking.NewLocal(db, clock)
	workflow = local
	_, err = workflow.TransitionTask(owner, task.ID, task.Revision, tracking.StartBuild, tracking.PRRevision{})
	if !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("superseded release should reject Build after reopen, got %v", err)
	}
	page, err := workflow.ListTaskDecisions(owner, task.ID, tracking.PageRequest{})
	check(t, err)
	reopened, err := local.GetTask(owner, task.ID)
	check(t, err)
	if len(page.Items) != 1 || page.Items[0] != released || reopened.OriginalReport != "Synthetic observations" {
		t.Fatalf("history or original report changed: task %+v, page %+v", reopened, page)
	}
	pr := tracking.PRRevision{Identity: "repo#100", Revision: "fixture-head"}
	outside, err := workflow.CreateExternalReview(owner, tracking.NewTask{Title: "External pull request"}, pr)
	check(t, err)
	if outside.Phase != tracking.PhaseQA || outside.Status != tracking.StatusQueued || outside.Plan != (tracking.PlanVersion{}) {
		t.Fatalf("external review did not start in QA with no plan: %+v", outside)
	}
	t.Log("reopened the workflow and immutable human decision, rejected a stale plan, and admitted an external PR directly to QA")
}

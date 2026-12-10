package tracking

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func rejectDamagedDecision(t *testing.T, local *Local, db *store.Store, task Task, decision HumanDecision, checkBuild bool) {
	t.Helper()
	request := PageRequest{Limit: 1}
	if decision.Version > 1 {
		request.Cursor = decisionNamespace(task.ProjectID, task.ID) + ":" + versionKey(decision.Version-1)
	}
	before, err := db.Events(0, 100)
	require(t, err)
	got, err := local.GetTaskDecision(task.ProjectID, task.ID, decision.Version)
	if !errors.Is(err, store.ErrCorrupt) || got != (HumanDecision{}) {
		t.Errorf("exact history returned %+v, %v; want no decision and %v", got, err, store.ErrCorrupt)
	}
	page, err := local.ListTaskDecisions(task.ProjectID, task.ID, request)
	if !errors.Is(err, store.ErrCorrupt) || len(page.Items) != 0 || page.NextCursor != "" {
		t.Errorf("paged history returned %+v, %v; want no page and %v", page, err, store.ErrCorrupt)
	}
	if checkBuild {
		_, err := local.TransitionTask(task.ProjectID, task.ID, task.Revision, StartBuild, task.PR)
		assertError(t, err, store.ErrCorrupt)
	}
	current, err := local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	assertEqual(t, current, task)
	after, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, after, before)
}

func replaceDecisionRow(t *testing.T, db *store.Store, decision HumanDecision) {
	t.Helper()
	raw, err := json.Marshal(decision)
	require(t, err)
	require(t, db.Write([]store.Change{{
		Namespace: decisionNamespace(decision.ProjectID, decision.TaskID), Key: versionKey(decision.Version), Value: raw,
	}}, []store.NewEvent{{Namespace: "fixture"}}))
}

func TestHistoryRejectsInternalDecisionSubjectDamage(t *testing.T) {
	pr := PRRevision{Identity: "repo#1", Revision: "head-a"}
	for _, action := range []DecisionAction{Release, Repair, ReturnToShaping, RetryQA, Stop} {
		t.Run(string(action), func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			task, _ = decide(t, local, task, Release, plan)
			task = advance(t, local, task, StartBuild, PRRevision{})
			task = advance(t, local, task, ReportBuildFailure, pr)
			switch action {
			case Release:
				task, _ = decide(t, local, task, ReturnToShaping, plan)
				task = advance(t, local, task, StartShaping, pr)
				task = advance(t, local, task, AwaitShapingDecision, pr)
			case RetryQA:
				task, _ = decide(t, local, task, Repair, plan)
				task = advance(t, local, task, StartBuild, pr)
				task = advance(t, local, task, ReportBuildReady, pr)
				task = advance(t, local, task, StartQA, pr)
				task = advance(t, local, task, ReportQAFindings, pr)
			}
			task, decision := decide(t, local, task, action, plan)
			foreignPlan := planArtifact(t, artifacts, createTask(t, local, owner))
			mutations := map[string]func(*HumanDecision){
				"foreign PR":   func(d *HumanDecision) { d.PR.Identity = "repo#2" },
				"foreign plan": func(d *HumanDecision) { d.Plan = foreignPlan },
				"missing plan": func(d *HumanDecision) { d.Plan = PlanVersion{} },
				"unknown version": func(d *HumanDecision) {
					d.Plan.Version++
				},
			}
			if action == RetryQA || action == Stop {
				mutations["missing PR"] = func(d *HumanDecision) { d.PR = PRRevision{} }
			}
			if action == Stop {
				next, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Superseding plan"}, strings.NewReader("Plan v2"))
				require(t, err)
				mutations["different committed version"] = func(d *HumanDecision) { d.Plan.Version = next.Version }
				mutations["different terminal head"] = func(d *HumanDecision) { d.PR.Revision = "head-b" }
				mutations["unknown version"] = func(d *HumanDecision) { d.Plan.Version = next.Version + 1 }
			}
			for name, mutate := range mutations {
				t.Run(name, func(t *testing.T) {
					damaged := decision
					mutate(&damaged)
					replaceDecisionRow(t, db, damaged)
					rejectDamagedDecision(t, local, db, task, damaged, action == Release || action == Repair)
				})
			}
		})
	}
}

func TestHistoryRejectsExternalDecisionSubjectDamage(t *testing.T) {
	pr := PRRevision{Identity: "repo#1", Revision: "head-a"}
	for _, action := range []DecisionAction{RetryQA, Stop} {
		t.Run(string(action), func(t *testing.T) {
			local, db, artifacts, owner, _ := workflowFixture(t)
			task, err := local.CreateExternalReview(owner, NewTask{Title: "External review"}, pr)
			require(t, err)
			if action == RetryQA {
				task = advance(t, local, task, StartQA, pr)
				task = advance(t, local, task, ReportQAIncomplete, pr)
			}
			task, decision := decide(t, local, task, action, PlanVersion{})
			evidence := planArtifact(t, artifacts, task)
			mutations := map[string]func(*HumanDecision){
				"foreign PR": func(d *HumanDecision) { d.PR.Identity = "repo#2" },
				"missing PR": func(d *HumanDecision) { d.PR = PRRevision{} },
				"plan":       func(d *HumanDecision) { d.Plan = evidence },
			}
			for _, internal := range []DecisionAction{Release, Repair, ReturnToShaping} {
				mutations[string(internal)] = func(d *HumanDecision) { d.Action, d.Plan = internal, evidence }
			}
			for name, mutate := range mutations {
				t.Run(name, func(t *testing.T) {
					damaged := decision
					mutate(&damaged)
					replaceDecisionRow(t, db, damaged)
					rejectDamagedDecision(t, local, db, task, damaged, false)
				})
			}
		})
	}
}

// A stop is reversible, but only reopening or completing can follow it, and
// the latest stop must match the stopped task.
func TestHistoryChecksStop(t *testing.T) {
	local, db, artifacts, _, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, _ = decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, PRRevision{})
	task = advance(t, local, task, ReportBuildFailure, PRRevision{})
	task, repair := decide(t, local, task, Repair, plan)
	prematureStop := repair
	prematureStop.Action = Stop
	t.Run("active task", func(t *testing.T) {
		replaceDecisionRow(t, db, prematureStop)
		rejectDamagedDecision(t, local, db, task, prematureStop, true)
		replaceDecisionRow(t, db, repair)
	})
	task, last := decide(t, local, task, Stop, plan)
	t.Run("stop after stop", func(t *testing.T) {
		assertEqual(t, prematureStop.Valid(), true)
		assertEqual(t, last.ReachableAfter(prematureStop), false)
		assertEqual(t, last.ReachableAfter(repair), true)
	})
	t.Run("missing final stop", func(t *testing.T) {
		damaged := last
		damaged.Action = ReturnToShaping
		replaceDecisionRow(t, db, damaged)
		rejectDamagedDecision(t, local, db, task, damaged, false)
	})
}

func TestHistoryRejectsFirstDecisionAsBuildRepair(t *testing.T) {
	local, db, artifacts, _, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, release := decide(t, local, task, Release, plan)
	forged := release
	forged.Action = Repair
	replaceDecisionRow(t, db, forged)
	rejectDamagedDecision(t, local, db, task, forged, true)
}

func TestHistoryRejectsFirstDecisionBeforeReleaseGate(t *testing.T) {
	local, db, artifacts, _, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, release := decide(t, local, task, Release, plan)
	release.ReviewedRevision--
	replaceDecisionRow(t, db, release)
	rejectDamagedDecision(t, local, db, task, release, true)
}

func TestHistoryRejectsDamagedPlanVersionMetadata(t *testing.T) {
	for _, damage := range []string{"uncommitted version", "missing head", "malformed head", "missing version", "malformed version"} {
		t.Run(damage, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			if damage == "uncommitted version" {
				next, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Superseding plan"}, strings.NewReader("Plan v2"))
				require(t, err)
				plan.Version = next.Version
			}
			task, decision := decide(t, local, task, Release, plan)
			change := store.Change{Namespace: artifactVersionNamespace(owner, task.ID, plan.ArtifactID), Key: versionKey(plan.Version)}
			switch damage {
			case "uncommitted version", "missing head", "malformed head":
				change.Namespace = historyNamespace("artifacts", owner, task.ID)
				change.Key = string(plan.ArtifactID)
				change.Value = []byte(versionKey(1))
				change.Delete = damage == "missing head"
				if damage == "malformed head" {
					change.Value = []byte("invalid")
				}
			case "missing version":
				change.Delete = true
			case "malformed version":
				change.Value = []byte("{}")
			}
			require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
			rejectDamagedDecision(t, local, db, task, decision, true)
		})
	}
}

func TestBuildRejectsRestoredAuthorizationForOldPRHead(t *testing.T) {
	local, db, artifacts, owner, task := workflowFixture(t)
	task = shape(t, local, task)
	plan := planArtifact(t, artifacts, task)
	task, _ = decide(t, local, task, Release, plan)
	task = advance(t, local, task, StartBuild, PRRevision{})
	pr := PRRevision{Identity: "repo#1", Revision: "head-a"}
	task = advance(t, local, task, ReportBuildFailure, pr)
	task, repair := decide(t, local, task, Repair, plan)
	pr.Revision = "head-b"
	task, err := local.UpdatePRRevision(owner, task.ID, task.Revision, pr)
	require(t, err)
	assertEqual(t, task.BuildDecisionVersion, uint64(0))

	task.BuildDecisionVersion = repair.Version
	raw, err := json.Marshal(task)
	require(t, err)
	require(t, db.Write([]store.Change{{
		Namespace: taskNamespace(owner), Key: string(task.ID), Value: raw,
	}}, []store.NewEvent{{Namespace: "fixture"}}))
	before, err := db.Events(0, 100)
	require(t, err)
	got, err := local.GetTaskDecision(owner, task.ID, repair.Version)
	require(t, err)
	assertEqual(t, got, repair)
	_, err = local.TransitionTask(owner, task.ID, task.Revision, StartBuild, task.PR)
	assertError(t, err, store.ErrCorrupt)
	after, err := db.Events(0, 100)
	require(t, err)
	assertEqual(t, after, before)
}

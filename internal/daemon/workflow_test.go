package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

var (
	workflowTaskID = tracking.TaskID(strings.Repeat("1", 32))
	parentTaskID   = tracking.TaskID(strings.Repeat("2", 32))
	otherTaskID    = tracking.TaskID(strings.Repeat("3", 32))
	workflowPlan   = tracking.PlanVersion{ArtifactID: tracking.ArtifactID(strings.Repeat("4", 32)), Version: 2}
	workflowPR     = tracking.PRRevision{Identity: "example/repo#4", Revision: "head"}
	workflowTime   = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

func workflowReply[R any](t *testing.T, method string, result any, valid, mutates bool, call func(Client) (R, error)) {
	t.Helper()
	wire, err := json.Marshal(map[string]any{"version": 1, "result": result})
	check(t, err)
	client, once := trackingReplyPeer(t, method, append(wire, '\n'))
	got, err := call(client)
	once()
	if valid {
		check(t, err)
		payload, err := json.Marshal(result)
		check(t, err)
		var want R
		check(t, json.Unmarshal(payload, &want))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("result = %#v, want %#v", got, want)
		}
		return
	}
	var zero R
	if !reflect.DeepEqual(got, zero) || !errors.Is(err, ErrProtocol) || errors.Is(err, ErrUncertainWrite) != mutates {
		t.Fatalf("result = %#v, error = %v, want zero, protocol=true, uncertain=%t", got, err, mutates)
	}
}

func workflowObject(t *testing.T, result any) map[string]any {
	t.Helper()
	data, err := json.Marshal(result)
	check(t, err)
	var fields map[string]any
	check(t, json.Unmarshal(data, &fields))
	return fields
}

func TestRelationshipResultContract(t *testing.T) {
	scope := taskScope{projectScope{projectOne}, workflowTaskID}
	for _, tc := range []struct {
		method, required string
		ack              RelationshipChange
		call             func(Client) (RelationshipChange, error)
	}{
		{relationshipAttach, "parent_id", scope.ack(relationshipAttach, "", parentTaskID, ""), func(c Client) (RelationshipChange, error) {
			return c.AttachTask(t.Context(), projectOne, workflowTaskID, parentTaskID)
		}},
		{relationshipDetach, "expected_parent_id", scope.ack(relationshipDetach, parentTaskID, "", ""), func(c Client) (RelationshipChange, error) {
			return c.DetachTask(t.Context(), projectOne, workflowTaskID, parentTaskID)
		}},
		{relationshipReparent, "expected_parent_id", scope.ack(relationshipReparent, parentTaskID, otherTaskID, ""), func(c Client) (RelationshipChange, error) {
			return c.ReparentTask(t.Context(), projectOne, workflowTaskID, parentTaskID, otherTaskID)
		}},
		{dependencyAdd, "prerequisite_id", scope.ack(dependencyAdd, "", "", parentTaskID), func(c Client) (RelationshipChange, error) {
			return c.AddDependency(t.Context(), projectOne, workflowTaskID, parentTaskID)
		}},
		{dependencyRemove, "prerequisite_id", scope.ack(dependencyRemove, "", "", parentTaskID), func(c Client) (RelationshipChange, error) {
			return c.RemoveDependency(t.Context(), projectOne, workflowTaskID, parentTaskID)
		}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			workflowReply(t, tc.method, tc.ack, true, true, tc.call)
			base := workflowObject(t, tc.ack)
			for _, patch := range []map[string]any{
				{"task_id": otherTaskID}, {"project_id": projectTwo}, {"action": "other"},
				{tc.required: nil}, {tc.required: ""}, {tc.required: workflowTaskID}, {"extra": true},
			} {
				obj := maps.Clone(base)
				maps.Copy(obj, patch)
				workflowReply(t, tc.method, obj, false, true, tc.call)
			}
			delete(base, tc.required)
			workflowReply(t, tc.method, base, false, true, tc.call)
		})
	}
	canonical := map[string]any{
		"project_id": projectOne, "task_id": workflowTaskID,
		"child_ids": []string{}, "dependency_ids": []string{}, "dependent_ids": []string{},
	}
	call := func(c Client) (RelationshipSnapshot, error) {
		return c.GetTaskRelationships(t.Context(), projectOne, workflowTaskID)
	}
	workflowReply(t, relationshipGet, canonical, true, false, call)
	for _, patch := range []map[string]any{
		{"project_id": projectTwo}, {"task_id": otherTaskID}, {"parent_id": workflowTaskID},
		{"parent_id": ""}, {"parent_id": "malformed"}, {"parent_id": nil}, {"child_ids": nil},
		{"dependency_ids": "wrong shape"}, {"dependent_ids": []any{nil}}, {"child_ids": []tracking.TaskID{workflowTaskID}},
		{"child_ids": []tracking.TaskID{otherTaskID, parentTaskID}},
		{"child_ids": []tracking.TaskID{parentTaskID, parentTaskID}},
		{"parent_id": parentTaskID, "child_ids": []tracking.TaskID{parentTaskID}},
		{"parent_id": parentTaskID, "dependency_ids": []tracking.TaskID{parentTaskID}},
		{"child_ids": []tracking.TaskID{parentTaskID}, "dependent_ids": []tracking.TaskID{parentTaskID}},
		{"dependency_ids": []tracking.TaskID{parentTaskID}, "dependent_ids": []tracking.TaskID{parentTaskID}},
	} {
		obj := maps.Clone(canonical)
		maps.Copy(obj, patch)
		workflowReply(t, relationshipGet, obj, false, false, call)
	}
	delete(canonical, "dependent_ids")
	workflowReply(t, relationshipGet, canonical, false, false, call)
}

func baseWorkflowTask() tracking.Task {
	return tracking.Task{
		ID: workflowTaskID, ProjectID: projectOne, Revision: 9, DecisionVersion: 1,
		Title: "Review", OriginalReport: "Reported", Description: "Reported", Priority: tracking.P4,
		Phase: tracking.PhaseQA, Status: tracking.StatusQueued, Plan: workflowPlan, PR: workflowPR,
		CreatedAt: workflowTime, UpdatedAt: workflowTime,
	}
}

func TestWorkflowTaskResultContract(t *testing.T) {
	task := baseWorkflowTask()
	step := func(c Client) (tracking.Task, error) {
		return c.TransitionTask(t.Context(), projectOne, workflowTaskID, 8, tracking.ReportBuildReady, workflowPlan, workflowPR)
	}
	workflowReply(t, workflowStep, task, true, true, step)
	for _, patch := range []map[string]any{
		{"project_id": projectTwo}, {"id": otherTaskID}, {"revision": 8}, {"revision": 10},
		{"status": "running"}, {"plan": nil}, {"pr": nil}, {"external_review": nil},
		{"plan": map[string]any{"artifact_id": workflowPlan.ArtifactID}},
		{"plan": map[string]any{"artifact_id": workflowPlan.ArtifactID, "version": 1}},
		{"pr": map[string]any{"identity": workflowPR.Identity, "revision": "older"}},
		{"pr": map[string]any{"identity": workflowPR.Identity, "revision": workflowPR.Revision, "provider": true}},
		{"pr": map[string]any{"identity": "", "revision": ""}},
	} {
		obj := workflowObject(t, task)
		maps.Copy(obj, patch)
		workflowReply(t, workflowStep, obj, false, true, step)
	}
	for _, omitted := range []string{"plan", "pr"} {
		obj := workflowObject(t, task)
		delete(obj, omitted)
		workflowReply(t, workflowStep, obj, false, true, step)
	}
	build := task
	build.Phase, build.Status = tracking.PhaseBuild, tracking.StatusRunning
	startBuild := func(c Client) (tracking.Task, error) {
		return c.TransitionTask(t.Context(), projectOne, workflowTaskID, 8, tracking.StartBuild, workflowPlan, workflowPR)
	}
	workflowReply(t, workflowStep, build, false, true, startBuild)
	build.BuildDecisionVersion = build.DecisionVersion
	workflowReply(t, workflowStep, build, true, true, startBuild)

	observe := func(c Client) (tracking.Task, error) {
		return c.UpdatePRRevision(t.Context(), projectOne, workflowTaskID, 8, workflowPR)
	}
	workflowReply(t, prObserve, task, true, true, observe)
	workflowReply(t, prObserve, build, false, true, observe)
	build.Revision = 8
	workflowReply(t, prObserve, build, true, true, observe)
	for _, patch := range []map[string]any{
		{"revision": 10}, {"revision": 7}, {"status": "failed"}, {"id": otherTaskID},
		{"status": "blocked", "stopped": true},
		{"pr": map[string]any{"identity": "wrong", "revision": workflowPR.Revision}},
		{"phase": "ship", "status": "waiting_for_user"},
	} {
		obj := workflowObject(t, task)
		maps.Copy(obj, patch)
		workflowReply(t, prObserve, obj, false, true, observe)
	}

	external := task
	external.Revision, external.DecisionVersion = 1, 0
	external.Plan, external.ExternalReview = tracking.PlanVersion{}, true
	create := func(c Client) (tracking.Task, error) {
		return c.CreateExternalReview(t.Context(), projectOne, tracking.NewTask{Title: "Review", OriginalReport: "Reported"}, workflowPR)
	}
	workflowReply(t, externalReviewCreate, external, true, true, create)
	for _, patch := range []map[string]any{
		{"title": "Other"}, {"description": "Other"}, {"original_report": "Other"}, {"priority": tracking.P2}, {"labels": []string{"other"}},
		{"project_id": projectTwo}, {"revision": 2}, {"status": "running"}, {"external_review": false},
		{"pr": map[string]any{"identity": workflowPR.Identity, "revision": "other"}},
	} {
		obj := workflowObject(t, external)
		maps.Copy(obj, patch)
		workflowReply(t, externalReviewCreate, obj, false, true, create)
	}
}

func releaseDecision() tracking.HumanDecision {
	return tracking.HumanDecision{
		ProjectID: projectOne, TaskID: workflowTaskID, Version: 1, ReviewedRevision: 4,
		Action: tracking.Release, Actor: "User", Plan: workflowPlan, RecordedAt: workflowTime,
	}
}

func TestDecisionReceiptContract(t *testing.T) {
	decision := releaseDecision()
	decision.Action, decision.Version, decision.ReviewedRevision, decision.PR = tracking.Repair, 2, 8, workflowPR
	task := baseWorkflowTask()
	task.Phase, task.Status = tracking.PhaseBuild, tracking.StatusQueued
	task.DecisionVersion, task.BuildDecisionVersion = decision.Version, decision.Version
	record := func(c Client) (DecisionReceipt, error) {
		return c.RecordHumanDecision(t.Context(), projectOne, workflowTaskID, 8, tracking.DecisionInput{
			Action: tracking.Repair, Actor: "User", Plan: workflowPlan, PR: workflowPR,
		})
	}
	valid := DecisionReceipt{Task: task, Decision: decision}
	workflowReply(t, decisionRecord, valid, true, true, record)
	t.Run("repair without prior release", func(t *testing.T) {
		first := valid
		first.Task.DecisionVersion, first.Task.BuildDecisionVersion, first.Decision.Version = 1, 1, 1
		workflowReply(t, decisionRecord, first, false, true, record)
	})
	for _, patch := range []map[string]any{
		{"task_id": otherTaskID}, {"project_id": projectTwo}, {"version": 3}, {"reviewed_revision": 7},
		{"action": tracking.Release}, {"actor": "Other"}, {"actor": nil}, {"recorded_at": nil},
		{"recorded_at": workflowTime.Add(time.Second)}, {"plan": nil}, {"pr": nil},
		{"plan": map[string]any{"artifact_id": workflowPlan.ArtifactID, "version": 3}},
		{"pr": map[string]any{"identity": workflowPR.Identity, "revision": ""}},
		{"pr": map[string]any{"identity": workflowPR.Identity, "revision": "different"}},
		{"unknown": "value"},
	} {
		obj := workflowObject(t, decision)
		maps.Copy(obj, patch)
		workflowReply(t, decisionRecord, map[string]any{"task": task, "decision": obj}, false, true, record)
	}
	for _, patch := range []map[string]any{
		{"id": otherTaskID}, {"project_id": projectTwo}, {"revision": 8}, {"revision": 10}, {"status": "running"},
		{"build_decision_version": 0}, {"decision_version": 3, "build_decision_version": 3},
		{"pr": map[string]any{"identity": workflowPR.Identity, "revision": "different"}},
		{"plan": map[string]any{"artifact_id": workflowPlan.ArtifactID, "version": 3}},
	} {
		obj := workflowObject(t, task)
		maps.Copy(obj, patch)
		workflowReply(t, decisionRecord, map[string]any{"task": obj, "decision": decision}, false, true, record)
	}
	for _, obj := range []map[string]any{
		{"task": task}, {"decision": decision}, {"task": nil, "decision": decision},
		{"task": task, "decision": nil}, {"task": task, "decision": decision, "extra": true},
	} {
		workflowReply(t, decisionRecord, obj, false, true, record)
	}

	for _, action := range []tracking.DecisionAction{tracking.RetryQA, tracking.ReturnToShaping, tracking.Stop} {
		t.Run(string(action), func(t *testing.T) {
			d := decision
			d.Action = action
			record := func(c Client) (DecisionReceipt, error) {
				input := tracking.DecisionInput{Action: action, Actor: d.Actor, Plan: d.Plan, PR: d.PR}
				return c.RecordHumanDecision(t.Context(), projectOne, workflowTaskID, 8, input)
			}
			workflowReply(t, decisionRecord, DecisionReceipt{task, d}, false, true, record)
		})
	}
}

func TestDecisionHistoryResultContract(t *testing.T) {
	base := releaseDecision()
	exact := func(c Client) (tracking.HumanDecision, error) {
		return c.GetTaskDecision(t.Context(), projectOne, workflowTaskID, 1)
	}
	workflowReply(t, decisionGet, base, true, false, exact)
	for _, patch := range []map[string]any{
		{"version": 3}, {"version": 0}, {"reviewed_revision": 0}, {"reviewed_revision": uint64(math.MaxUint64)},
		{"task_id": parentTaskID}, {"project_id": projectTwo}, {"action": "automated"},
		{"actor": ""}, {"recorded_at": time.Time{}}, {"plan": map[string]any{"artifact_id": "bad", "version": 2}},
	} {
		obj := workflowObject(t, base)
		maps.Copy(obj, patch)
		workflowReply(t, decisionGet, obj, false, false, exact)
	}
	for _, absent := range []string{"plan", "task_id", "project_id", "action", "actor", "reviewed_revision", "recorded_at"} {
		obj := workflowObject(t, base)
		delete(obj, absent)
		workflowReply(t, decisionGet, obj, false, false, exact)
	}
	externalRetry := base
	externalRetry.Action, externalRetry.Plan, externalRetry.PR = tracking.RetryQA, tracking.PlanVersion{}, workflowPR
	workflowReply(t, decisionGet, externalRetry, true, false, exact)
	missingPR := externalRetry
	missingPR.PR = tracking.PRRevision{}
	workflowReply(t, decisionGet, missingPR, false, false, exact)
	stop := base
	stop.Action, stop.Plan, stop.PR = tracking.Stop, tracking.PlanVersion{}, tracking.PRRevision{}
	workflowReply(t, decisionGet, stop, true, false, exact)
	for _, action := range []tracking.DecisionAction{tracking.Repair, tracking.ReturnToShaping, tracking.RetryQA, tracking.Stop, tracking.Release} {
		t.Run("invalid first "+string(action), func(t *testing.T) {
			first := base
			first.Action = action
			if action == tracking.RetryQA || action == tracking.Release {
				first.PR = workflowPR
			}
			workflowReply(t, decisionGet, first, false, false, exact)
		})
	}

	page := func(cursor string, limit int) func(Client) (tracking.Page[tracking.HumanDecision], error) {
		return func(c Client) (tracking.Page[tracking.HumanDecision], error) {
			return c.ListTaskDecisions(t.Context(), projectOne, workflowTaskID, tracking.PageRequest{Cursor: cursor, Limit: limit})
		}
	}
	second := base
	second.Version, second.ReviewedRevision, second.Action, second.PR = 2, 7, tracking.Repair, workflowPR
	exactSecond := func(c Client) (tracking.HumanDecision, error) {
		return c.GetTaskDecision(t.Context(), projectOne, workflowTaskID, 2)
	}
	workflowReply(t, decisionGet, second, true, false, exactSecond)
	workflowReply(t, decisionGet, base, false, false, exactSecond)
	t.Run("second decision cannot release again", func(t *testing.T) {
		secondRelease := second
		secondRelease.Action = tracking.Release
		workflowReply(t, decisionGet, secondRelease, false, false, exactSecond)
	})
	records := []tracking.HumanDecision{base, second}
	workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: records, NextCursor: "opaque☃"}, true, false, page("", 2))
	workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: records[1:]}, true, false, page("opaque☃", 1))
	for _, cursor := range []string{"", "opaque☃"} {
		workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: []tracking.HumanDecision{}}, true, false, page(cursor, 1))
	}
	for _, tc := range []struct {
		limit  int
		cursor string
		body   any
	}{
		{1, "", map[string]any{"items": records, "next_cursor": ""}},
		{2, "", map[string]any{"items": records[:1], "next_cursor": "short"}},
		{1, "repeat", map[string]any{"items": records[1:], "next_cursor": "repeat"}},
		{1, "", map[string]any{"items": records[1:], "next_cursor": ""}},
		{1, "opaque", map[string]any{"items": records[:1], "next_cursor": ""}},
		{1, "", map[string]any{"items": nil, "next_cursor": ""}},
		{1, "", map[string]any{"items": []tracking.HumanDecision{}, "next_cursor": nil}},
		{1, "", map[string]any{"items": []tracking.HumanDecision{}}},
		{1, "", map[string]any{"next_cursor": ""}},
		{1, "", map[string]any{"items": []any{nil}, "next_cursor": ""}},
		{1, "", map[string]any{"items": []tracking.HumanDecision{stop}, "next_cursor": "more"}},
		{2, "", map[string]any{"items": []tracking.HumanDecision{stop, second}, "next_cursor": ""}},
		{2, "", map[string]any{"items": []tracking.HumanDecision{base, base}, "next_cursor": ""}},
	} {
		workflowReply(t, decisionList, tc.body, false, false, page(tc.cursor, tc.limit))
	}
	for _, patch := range []map[string]any{
		{"version": 3}, {"reviewed_revision": 4}, {"recorded_at": workflowTime.Add(-time.Second)},
		{"project_id": projectTwo}, {"task_id": parentTaskID},
	} {
		obj := workflowObject(t, second)
		maps.Copy(obj, patch)
		workflowReply(t, decisionList, map[string]any{"items": []any{base, obj}, "next_cursor": ""}, false, false, page("", 2))
	}
	t.Run("repair without prior release", func(t *testing.T) {
		first := second
		first.Version = 1
		workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: []tracking.HumanDecision{first}}, false, false, page("", 1))
	})
	t.Run("continuation at revision limit", func(t *testing.T) {
		last := base
		last.ReviewedRevision = math.MaxUint64 - 1
		result := tracking.Page[tracking.HumanDecision]{Items: []tracking.HumanDecision{last}, NextCursor: "opaque☃"}
		workflowReply(t, decisionList, result, false, false, page("", 1))
		result.NextCursor = ""
		workflowReply(t, decisionList, result, true, false, page("", 1))
		result.Items[0].ReviewedRevision--
		result.NextCursor = "opaque☃"
		workflowReply(t, decisionList, result, true, false, page("", 1))
	})
}

func TestDecisionHistoryPreservesSelectedPlan(t *testing.T) {
	release := releaseDecision()
	repair := release
	repair.Action, repair.Version, repair.ReviewedRevision, repair.PR = tracking.Repair, 2, 7, workflowPR
	nextPlan := release.Plan
	nextPlan.Version++
	assertPage := func(t *testing.T, valid bool, cursor string, items ...tracking.HumanDecision) {
		t.Helper()
		call := func(c Client) (tracking.Page[tracking.HumanDecision], error) {
			return c.ListTaskDecisions(t.Context(), projectOne, workflowTaskID, tracking.PageRequest{Cursor: cursor, Limit: len(items)})
		}
		workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: items}, valid, false, call)
	}
	for _, action := range []tracking.DecisionAction{tracking.Repair, tracking.RetryQA, tracking.ReturnToShaping, tracking.Stop} {
		t.Run("changed plan on "+string(action), func(t *testing.T) {
			next := repair
			next.Action, next.ReviewedRevision = action, 9
			assertPage(t, true, "", release, next)
			next.Plan = nextPlan
			assertPage(t, false, "", release, next)
		})
	}
	withdrawal := repair
	withdrawal.Action, withdrawal.Version, withdrawal.ReviewedRevision = tracking.ReturnToShaping, 3, 8
	reselection := withdrawal
	reselection.Action, reselection.Version, reselection.ReviewedRevision = tracking.Release, 4, 12
	reselection.Plan, reselection.PR.Revision = nextPlan, "new-head"
	assertPage(t, true, "", release, repair, withdrawal, reselection)
	skipped := reselection
	skipped.Version = withdrawal.Version
	t.Run("release without withdrawal", func(t *testing.T) {
		assertPage(t, false, "opaque☃", repair, skipped)
	})
	t.Run("repair after withdrawal", func(t *testing.T) {
		bad := reselection
		bad.Action, bad.Plan = tracking.Repair, withdrawal.Plan
		assertPage(t, false, "opaque☃", withdrawal, bad)
	})
	t.Run("stop after withdrawal", func(t *testing.T) {
		stop := reselection
		stop.Action = tracking.Stop
		assertPage(t, false, "opaque☃", withdrawal, stop)
		stop.Plan = tracking.PlanVersion{}
		assertPage(t, true, "opaque☃", withdrawal, stop)
	})
	t.Run("PR identity change", func(t *testing.T) {
		bad := withdrawal
		bad.PR.Identity = "elsewhere"
		assertPage(t, false, "opaque☃", repair, bad)
	})
	t.Run("new PR during shaping", func(t *testing.T) {
		noPR := withdrawal
		noPR.PR = tracking.PRRevision{}
		assertPage(t, false, "opaque☃", noPR, reselection)
		next := reselection
		next.PR = tracking.PRRevision{}
		assertPage(t, true, "opaque☃", noPR, next)
	})
}

func TestWorkflowRejectsInvalidTypedInputs(t *testing.T) {
	c := Client{RuntimeDir: "socket must not be used"}
	ctx := t.Context()
	for _, owner := range []project.ID{"bad", projectOne} {
		for _, task := range []tracking.TaskID{"bad", workflowTaskID} {
			if owner == projectOne && task == workflowTaskID {
				continue
			}
			_, err := c.GetTaskRelationships(ctx, owner, task)
			wantError(t, err, tracking.ErrInvalid)
			_, err = c.AttachTask(ctx, owner, task, parentTaskID)
			wantError(t, err, tracking.ErrInvalid)
			_, err = c.GetTaskDecision(ctx, owner, task, 1)
			wantError(t, err, tracking.ErrInvalid)
			_, err = c.ListTaskDecisions(ctx, owner, task, tracking.PageRequest{})
			wantError(t, err, tracking.ErrInvalid)
		}
	}
	_, err := c.GetTaskDecision(ctx, projectOne, workflowTaskID, 0)
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.CreateExternalReview(ctx, projectOne, tracking.NewTask{Title: "Task"}, tracking.PRRevision{})
	wantError(t, err, tracking.ErrInvalid)
	for _, revision := range []uint64{0, 1} {
		_, err := c.UpdatePRRevision(ctx, projectOne, workflowTaskID, revision, tracking.PRRevision{Identity: "pr"})
		wantError(t, err, tracking.ErrInvalid)
		_, err = c.RecordHumanDecision(ctx, projectOne, workflowTaskID, revision, tracking.DecisionInput{Action: tracking.Stop})
		wantError(t, err, tracking.ErrInvalid)
		_, err = c.TransitionTask(ctx, projectOne, workflowTaskID, revision, tracking.ReportBuildReady, workflowPlan, tracking.PRRevision{})
		wantError(t, err, tracking.ErrInvalid)
	}
	for _, subject := range []struct {
		plan tracking.PlanVersion
		pr   tracking.PRRevision
	}{
		{tracking.PlanVersion{ArtifactID: workflowPlan.ArtifactID}, workflowPR},
		{workflowPlan, tracking.PRRevision{Identity: workflowPR.Identity}},
	} {
		_, err := c.TransitionTask(ctx, projectOne, workflowTaskID, 1, tracking.StartQA, subject.plan, subject.pr)
		wantError(t, err, tracking.ErrInvalid)
	}
}

func TestWorkflowWireRejectsMalformedRequests(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	c := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := c.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Scope"})
	check(t, err)
	task, err := c.CreateTask(t.Context(), projectOne, tracking.NewTask{Title: "Sample"})
	check(t, err)
	scope := fmt.Sprintf(`"project_id":%q,"task_id":%q`, projectOne, task.ID)
	for _, tc := range []struct {
		method, params, code string
	}{
		{workflowStep, scope + `,"step":"shaping_queued"`, "invalid_input"},
		{workflowStep, scope + `,"step":"shaping_queued","revision":1,"status":"running"`, "invalid_request"},
		{workflowStep, scope + `,"step":"shaping_queued","revision":1,"plan":{}`, "invalid_request"},
		{workflowStep, scope + `,"step":"shaping_queued","revision":1,"plan":null`, "invalid_request"},
		{workflowStep, scope + `,"step":"shaping_queued","revision":1,"pr":{"identity":"test"}`, "invalid_request"},
		{decisionRecord, scope + `,"action":"stop","revision":1,"actor":"Agent","actor":"Human"`, "invalid_request"},
		{decisionRecord, scope + `,"action":"stop","revision":1`, "invalid_input"},
		{decisionRecord, scope + `,"action":"approved","revision":1,"actor":"Agent"`, "invalid_input"},
		{decisionRecord, scope + `,"action":"stop","revision":1,"actor":"` + strings.Repeat("x", maxTrackingRequest) + `"`, "request_too_large"},
		{decisionGet, scope + `,"version":null`, "invalid_request"},
		{decisionList, scope + `,"cursor":"bogus"`, "invalid_input"},
		{decisionList, fmt.Sprintf(`"project_id":%q,"task_id":"bogus"`, projectOne), "invalid_input"},
		{relationshipAttach, scope, "invalid_input"},
		{relationshipReparent, scope + `,"parent_id":null`, "invalid_request"},
		{dependencyAdd, scope + fmt.Sprintf(`,"prerequisite_id":%q,"extra":false`, task.ID), "invalid_request"},
	} {
		frame := fmt.Sprintf("{\"version\":1,\"method\":%q,\"params\":{%s}}\n", tc.method, tc.params)
		reply := rawTracking(t, cfg, frame)
		want := fmt.Sprintf("{\"version\":1,\"error\":%q}\n", tc.code)
		if string(reply) != want {
			t.Fatalf("%s reply = %s, want %s", tc.method, reply, want)
		}
	}
	got, err := c.GetTask(t.Context(), projectOne, task.ID)
	check(t, err)
	if !reflect.DeepEqual(got, task) {
		t.Fatalf("malformed request mutated task: %#v", got)
	}
	history, err := c.ListTaskDecisions(t.Context(), projectOne, task.ID, tracking.PageRequest{})
	check(t, err)
	if len(history.Items) != 0 || history.NextCursor != "" {
		t.Fatalf("malformed request recorded decisions: %#v", history)
	}
	graph, err := c.GetTaskRelationships(t.Context(), projectOne, task.ID)
	check(t, err)
	if graph.ParentID != "" || len(graph.ChildIDs)+len(graph.DependencyIDs)+len(graph.DependentIDs) != 0 {
		t.Fatalf("malformed request changed graph: %#v", graph)
	}
}

func TestWorkflowRejectsImpossibleTaskResults(t *testing.T) {
	t.Run("external task after build ready", func(t *testing.T) {
		task := baseWorkflowTask()
		task.ExternalReview, task.Plan = true, tracking.PlanVersion{}
		workflowReply(t, workflowStep, task, false, true, func(c Client) (tracking.Task, error) {
			return c.TransitionTask(t.Context(), projectOne, workflowTaskID, 8, tracking.ReportBuildReady, tracking.PlanVersion{}, workflowPR)
		})
	})
	t.Run("linked PR after initial shaping queue", func(t *testing.T) {
		task := baseWorkflowTask()
		task.Phase, task.Status = tracking.PhaseShaping, tracking.StatusQueued
		task.DecisionVersion, task.Plan = 0, tracking.PlanVersion{}
		workflowReply(t, workflowStep, task, false, true, func(c Client) (tracking.Task, error) {
			return c.TransitionTask(t.Context(), projectOne, workflowTaskID, 8, tracking.QueueShaping, tracking.PlanVersion{}, workflowPR)
		})
	})
	t.Run("decision history after initial shaping queue", func(t *testing.T) {
		task := baseWorkflowTask()
		task.Phase, task.Status = tracking.PhaseShaping, tracking.StatusQueued
		task.Plan, task.PR = tracking.PlanVersion{}, tracking.PRRevision{}
		workflowReply(t, workflowStep, task, false, true, func(c Client) (tracking.Task, error) {
			return c.TransitionTask(t.Context(), projectOne, workflowTaskID, 8, tracking.QueueShaping, task.Plan, task.PR)
		})
	})
	t.Run("unchanged head at exhausted revision", func(t *testing.T) {
		task := baseWorkflowTask()
		task.Revision = math.MaxUint64
		workflowReply(t, prObserve, task, false, true, func(c Client) (tracking.Task, error) {
			return c.UpdatePRRevision(t.Context(), projectOne, workflowTaskID, math.MaxUint64, workflowPR)
		})
	})
}

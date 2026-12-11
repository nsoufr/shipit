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
		"graph_revision": (tracking.TaskRelationships{}).ReviewRevision(projectOne, workflowTaskID, 0),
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
		{"graph_revision": strings.Repeat("a", 64)}, {"graph_generation": 5},
	} {
		obj := maps.Clone(canonical)
		maps.Copy(obj, patch)
		workflowReply(t, relationshipGet, obj, false, false, call)
	}
	delete(canonical, "dependent_ids")
	workflowReply(t, relationshipGet, canonical, false, false, call)
}

func releaseDecision() tracking.HumanDecision {
	return tracking.HumanDecision{
		ProjectID: projectOne, TaskID: workflowTaskID, Version: 1, ReviewedRevision: 4,
		Action: tracking.Release, Actor: "User", Plan: workflowPlan, RecordedAt: workflowTime,
	}
}

func TestDecisionHistoryResultContract(t *testing.T) {
	base := releaseDecision()
	exact := func(c Client) (tracking.HumanDecision, error) {
		return c.GetTaskDecision(t.Context(), projectOne, workflowTaskID, 1)
	}
	workflowReply(t, decisionGet, base, true, false, exact)
	for _, patch := range []map[string]any{
		{"pr": map[string]any{"identity": "legacy"}}, {"version": 3}, {"version": 0}, {"reviewed_revision": 0}, {"reviewed_revision": uint64(math.MaxUint64)},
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
	records := []tracking.HumanDecision{base, second}
	workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: records, NextCursor: "opaque☃"}, true, false, page("", 2))
	workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: records[1:]}, true, false, page("opaque☃", 1))
	// A stop is reversible, so more decisions can follow it.
	workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: []tracking.HumanDecision{stop}, NextCursor: "more"}, true, false, page("", 1))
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
		{2, "", map[string]any{"items": []tracking.HumanDecision{base, base}, "next_cursor": ""}},
	} {
		workflowReply(t, decisionList, tc.body, false, false, page(tc.cursor, tc.limit))
	}
	for _, patch := range []map[string]any{
		{"pr": map[string]any{"identity": "legacy"}}, {"version": 3}, {"reviewed_revision": 4}, {"recorded_at": workflowTime.Add(-time.Second)},
		{"project_id": projectTwo}, {"task_id": parentTaskID},
	} {
		obj := workflowObject(t, second)
		maps.Copy(obj, patch)
		workflowReply(t, decisionList, map[string]any{"items": []any{base, obj}, "next_cursor": ""}, false, false, page("", 2))
	}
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

func workflowDecisionPageReply(t *testing.T, cursor string, valid bool, items ...tracking.HumanDecision) {
	t.Helper()
	workflowReply(t, decisionList, tracking.Page[tracking.HumanDecision]{Items: items}, valid, false,
		func(c Client) (tracking.Page[tracking.HumanDecision], error) {
			return c.ListTaskDecisions(t.Context(), projectOne, workflowTaskID, tracking.PageRequest{Cursor: cursor, Limit: len(items)})
		})
}

func TestDecisionHistoryReadsRecordedSubjectsWithoutReplayingWorkflow(t *testing.T) {
	first := releaseDecision()
	second := first
	second.Version, second.ReviewedRevision = 2, first.ReviewedRevision+1
	second.Plan.Version++
	second.PR = workflowPR
	workflowDecisionPageReply(t, "", true, first, second)

	// A free workflow retains each selected subject. History still requires
	// consecutive decision versions and increasing reviewed task revisions.
	wrong := second
	wrong.ReviewedRevision = first.ReviewedRevision
	workflowDecisionPageReply(t, "", false, first, wrong)
	wrong = second
	wrong.Version++
	workflowDecisionPageReply(t, "", false, first, wrong)
}

func TestDecisionPageTracksObservedArtifactVersions(t *testing.T) {
	release := releaseDecision()
	withdrawal := release
	withdrawal.Action, withdrawal.Version, withdrawal.ReviewedRevision = tracking.ReturnToShaping, 2, 5
	reselect := release
	reselect.Version, reselect.ReviewedRevision = 3, 8
	reselect.Plan.Version = 1
	workflowDecisionPageReply(t, "opaque☃", false, withdrawal, reselect)

	other := reselect
	other.Plan.ArtifactID = tracking.ArtifactID(strings.Repeat("5", 32))
	otherWithdrawal := other
	otherWithdrawal.Action, otherWithdrawal.Version, otherWithdrawal.ReviewedRevision = tracking.ReturnToShaping, 4, 9
	reselect.Version, reselect.ReviewedRevision = 5, 12
	workflowDecisionPageReply(t, "", false, release, withdrawal, other, otherWithdrawal, reselect)
	// An opaque continuation does not carry the prior page's artifact floor.
	workflowDecisionPageReply(t, "opaque☃", true, other, otherWithdrawal, reselect)
	reselect.Plan.Version = release.Plan.Version
	workflowDecisionPageReply(t, "", true, release, withdrawal, other, otherWithdrawal, reselect)
	reselect.Plan.Version++
	workflowDecisionPageReply(t, "", true, release, withdrawal, other, otherWithdrawal, reselect)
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
		{"workflow.step", scope + `,"revision":1,"step":"shaping_queued"`, "unknown_method"},
		{"workflow.create_external_review", scope, "unknown_method"},
		{"workflow.observe_pr", scope, "unknown_method"},
		{"decision.record", scope + `,"action":"stop","revision":1,"actor":"Operator"`, "unknown_method"},
		{"pr.review", scope, "unknown_method"},
		{"pr.merge", scope, "unknown_method"},
		{"tad.publish", scope, "unknown_method"},
		{"tad.decide", scope, "unknown_method"},
		{"project.probe.investigate", scope, "unknown_method"},
		{"project.probe.cancel", scope, "unknown_method"},
		{"project.probe.accept", scope, "unknown_method"},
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
	_, err = c.GetTaskDecision(t.Context(), projectOne, task.ID, 1)
	wantError(t, err, tracking.ErrNotFound)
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

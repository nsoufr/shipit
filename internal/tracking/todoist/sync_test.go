package todoist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

const (
	op1   OperationID = "10000000-0000-4000-8000-000000000001"
	op2   OperationID = "10000000-0000-4000-8000-000000000002"
	op3   OperationID = "10000000-0000-4000-8000-000000000003"
	op4   OperationID = "10000000-0000-4000-8000-000000000004"
	temp1 TempID      = "20000000-0000-4000-8000-000000000001"
	temp2 TempID      = "20000000-0000-4000-8000-000000000002"
	temp3 TempID      = "20000000-0000-4000-8000-000000000003"
)

func ptr[T any](value T) *T { return &value }

func TestSyncAcknowledgesPartialBatchAndPreservesPayload(t *testing.T) {
	content := " + @not-a-label & % 🚀\n "
	labels := []string{"keep"}
	project, err := AddProject(op1, temp1, ProjectFields{Name: "Project + &"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := AddTask(op2, temp2, Location{Project: Temporary(temp1)}, TaskFields{Content: ptr(content), Labels: &labels})
	if err != nil {
		t.Fatal(err)
	}
	labels[0] = "changed after construction"
	comment, err := AddComment(op3, temp3, CommentTarget{Task: Temporary(temp2)}, content)
	if err != nil {
		t.Fatal(err)
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/sync" ||
			r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
			r.Header.Get("Authorization") != "Bearer "+fixtureToken || r.Header.Get("X-Request-Id") != "" {
			t.Errorf("unexpected mutation request: %s %s", r.Method, r.URL)
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		var wire []struct {
			UUID   string
			Type   string
			TempID string `json:"temp_id"`
			Args   map[string]any
		}
		if err := json.Unmarshal([]byte(r.PostForm.Get("commands")), &wire); err != nil || len(wire) != 3 {
			t.Errorf("commands: %+v, %v", wire, err)
			return
		}
		if wire[0].UUID != string(op1) || wire[0].Type != "project_add" || wire[0].TempID != string(temp1) ||
			wire[1].Type != "item_add" || wire[1].Args["project_id"] != string(temp1) ||
			wire[1].Args["content"] != content || wire[1].Args["auto_parse_labels"] != false ||
			!slices.Equal(wire[1].Args["labels"].([]any), []any{"keep"}) ||
			wire[2].Type != "note_add" || wire[2].Args["item_id"] != string(temp2) || wire[2].Args["content"] != content {
			t.Errorf("provider envelope: %+v", wire)
		}
		fmt.Fprintf(w, `{"sync_status":{%q:"ok",%q:{"error_code":15,"error":"%s","http_code":400}}, "temp_id_mapping":{%q:"00009007199254740993"}}`, op1, op2, fixtureToken, temp1)
	}
	result, err := fixture(t, handler).Execute(context.Background(), project, task, comment)
	if err == nil || len(result) != 3 || result[0].Outcome != Succeeded ||
		result[0].ResourceID != "00009007199254740993" || result[0].TempID != temp1 ||
		result[1].Outcome != Rejected || result[1].ErrorCode != 15 ||
		result[2].Outcome != Uncertain || result[2].UUID != op3 {
		t.Fatalf("expected mixed receipts, got %+v, %v", result, err)
	}
}

func TestProjectionPreservesLabelsAndParent(t *testing.T) {
	task := Task{ID: "child", ProjectID: "project", ParentID: "parent", SectionID: "backlog", Content: "report @shipit-status-v1-complete",
		Priority: 4, Checked: ptr(false), Labels: []string{"User + label", "shipit-status-v1-queued"}}
	sections := []Section{
		{ID: "backlog", ProjectID: "project", Name: "Backlog"},
		{ID: "build", ProjectID: "project", Name: "Build"},
	}
	bound, err := BindSections("project", map[tracking.Phase]ResourceID{tracking.PhaseBacklog: "backlog", tracking.PhaseBuild: "build"}, sections)
	if err != nil {
		t.Fatal(err)
	}
	parent := task
	parent.ID, parent.ParentID = "parent", ""
	got, err := bound.Observe(task, &parent)
	if err != nil || got.Phase != tracking.PhaseBacklog || got.Status != tracking.StatusQueued {
		t.Fatalf("wrong observed position: %+v, %v", got, err)
	}
	updated, err := bound.Project(task, &parent, Position{Phase: tracking.PhaseBacklog, Status: tracking.StatusBlocked})
	if err != nil || updated.SectionID != "" || !slices.Equal(updated.Labels, []string{"User + label", "shipit-status-v1-blocked"}) {
		t.Fatalf("expected a status-only patch preserving hierarchy: %+v, %v", updated, err)
	}
	if patch, err := bound.Project(task, &parent, got); err != nil || patch.SectionID != "" || patch.Labels != nil {
		t.Fatalf("matching child status must be a no-op: %+v, %v", patch, err)
	}
	updated, err = bound.Project(task, &parent, Position{Phase: tracking.PhaseBuild, Status: tracking.StatusQueued})
	if err == nil || updated.SectionID != "" || updated.Labels != nil {
		t.Fatalf("phase move of child must be explicit unsupported: %+v, %v", updated, err)
	}
	parent.CompletedAt = ptr("2026-10-01T00:00:00Z")
	if seen, err := bound.Observe(task, &parent); !errors.Is(err, GapHierarchy) || seen != (Position{}) {
		t.Fatalf("completed parent supplied placement: %+v, %v", seen, err)
	}
	if patch, err := bound.Project(task, &parent, Position{Phase: tracking.PhaseBacklog, Status: tracking.StatusBlocked}); !errors.Is(err, GapHierarchy) || patch.SectionID != "" || patch.Labels != nil {
		t.Fatalf("completed parent allowed an active child patch: %+v, %v", patch, err)
	}
}

func TestCommandBuildersUseSupportedSyncFields(t *testing.T) {
	project := Existing("project/opaque")
	task := Existing("task+opaque")
	section := Existing("section+opaque")
	add, err := AddSection(op1, temp1, project, "Build + %")
	checkWire(t, add, err, op1, temp1, "section_add", map[string]any{"project_id": "project/opaque", "name": "Build + %"})
	update, err := UpdateSection(op1, section, "QA")
	checkWire(t, update, err, op1, "", "section_update", map[string]any{"id": "section+opaque", "name": "QA"})
	update, err = UpdateProject(op1, project, ProjectFields{Name: "New project"})
	checkWire(t, update, err, op1, "", "project_update", map[string]any{"id": "project/opaque", "name": "New project"})
	add, err = AddTask(op1, temp1, Location{Project: project, Section: section},
		TaskFields{Content: ptr("  literal § "), Description: ptr(""), Priority: ptr(tracking.P1)})
	checkWire(t, add, err, op1, temp1, "item_add", map[string]any{
		"project_id": "project/opaque", "section_id": "section+opaque", "content": "  literal § ",
		"description": "", "priority": float64(4), "auto_parse_labels": false,
	})
	add, err = AddTask(op1, temp1, Location{Project: project, Parent: task}, TaskFields{Content: ptr("child")})
	checkWire(t, add, err, op1, temp1, "item_add", map[string]any{
		"project_id": "project/opaque", "parent_id": "task+opaque", "content": "child", "auto_parse_labels": false,
	})
	var clear []string
	update, err = UpdateTask(op1, task, TaskFields{Labels: &clear})
	checkWire(t, update, err, op1, "", "item_update", map[string]any{"id": "task+opaque", "labels": []any{}})
	update, err = MoveTask(op1, task, Location{Project: project})
	checkWire(t, update, err, op1, "", "item_move", map[string]any{"id": "task+opaque", "project_id": "project/opaque"})
	update, err = MoveTask(op1, task, Location{Parent: Existing("parent")})
	checkWire(t, update, err, op1, "", "item_move", map[string]any{"id": "task+opaque", "parent_id": "parent"})
	update, err = MoveTask(op1, task, Location{Section: section})
	checkWire(t, update, err, op1, "", "item_move", map[string]any{"id": "task+opaque", "section_id": "section+opaque"})
	add, err = AddComment(op1, temp1, CommentTarget{Project: project}, "Project note")
	checkWire(t, add, err, op1, temp1, "note_add", map[string]any{"project_id": "project/opaque", "content": "Project note"})
}

func checkWire(t *testing.T, cmd Command, err error, id OperationID, temp TempID, kind string, args map[string]any) {
	t.Helper()
	if err != nil || cmd.UUID() != id || cmd.TempID() != temp {
		t.Fatalf("construct %s: %v", kind, err)
	}
	wire, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"uuid": string(id), "type": kind, "args": args}
	if temp != "" {
		want["temp_id"] = string(temp)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: want %+v, got %+v", kind, want, got)
	}
}

func TestCommandBuildersRejectUnsupportedOrMalformedIntent(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		build func() (Command, error)
		want  error
	}{
		{"unsupported project description", func() (Command, error) {
			return AddProject(op1, temp1, ProjectFields{Name: "name", Description: ptr("details")})
		}, ErrUnsupported},
		{"empty project name", func() (Command, error) { return UpdateProject(op1, Existing("pr"), ProjectFields{}) }, ErrInvalid},
		{"empty section name", func() (Command, error) { return AddSection(op1, temp1, Existing("pr"), "") }, ErrInvalid},
		{"empty section update", func() (Command, error) { return UpdateSection(op1, Existing("sec"), "") }, ErrInvalid},
		{"invalid op UUID", func() (Command, error) { return UpdateSection("bad", Existing("sec"), "QA") }, ErrInvalid},
		{"invalid temp UUID", func() (Command, error) { return AddProject(op1, "tmp-123", ProjectFields{Name: "name"}) }, ErrInvalid},
		{"UI project placeholder", func() (Command, error) { return AddSection(op1, temp1, Existing("tmp-project"), "QA") }, ErrInvalid},
		{"invalid UTF8 name", func() (Command, error) { return AddProject(op1, temp1, ProjectFields{Name: "\xff"}) }, ErrInvalid},
		{"invalid priority", func() (Command, error) {
			return UpdateTask(op1, Existing("task"), TaskFields{Priority: ptr(tracking.Priority(5))})
		}, ErrInvalid},
		{"empty task title", func() (Command, error) { return UpdateTask(op1, Existing("task"), TaskFields{Content: ptr("")}) }, ErrInvalid},
		{"empty edit", func() (Command, error) { return UpdateTask(op1, Existing("task"), TaskFields{}) }, ErrInvalid},
		{"no task title", func() (Command, error) { return AddTask(op1, temp1, Location{Project: Existing("pr")}, TaskFields{}) }, ErrInvalid},
		{"combined child and section", func() (Command, error) {
			return AddTask(op1, temp1, Location{Project: Existing("pr"), Section: Existing("sec"), Parent: Existing("parent")}, TaskFields{Content: ptr("title")})
		}, ErrInvalid},
		{"no project", func() (Command, error) {
			return AddTask(op1, temp1, Location{Section: Existing("sec")}, TaskFields{Content: ptr("title")})
		}, ErrInvalid},
		{"no destination", func() (Command, error) { return MoveTask(op1, Existing("task"), Location{}) }, ErrInvalid},
		{"multiple destinations", func() (Command, error) {
			return MoveTask(op1, Existing("task"), Location{Section: Existing("sec"), Parent: Existing("parent")})
		}, ErrInvalid},
		{"self parent", func() (Command, error) { return MoveTask(op1, Existing("task"), Location{Parent: Existing("task")}) }, ErrInvalid},
		{"multiple comment scopes", func() (Command, error) {
			return AddComment(op1, temp1, CommentTarget{Project: Existing("pr"), Task: Existing("task")}, "note")
		}, ErrInvalid},
		{"no comment target", func() (Command, error) { return AddComment(op1, temp1, CommentTarget{}, "note") }, ErrInvalid},
		{"empty comment", func() (Command, error) { return AddComment(op1, temp1, CommentTarget{Task: Existing("task")}, "") }, ErrInvalid},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			got, err := scenario.build()
			if !errors.Is(err, scenario.want) || got.UUID() != "" {
				t.Fatalf("expected %v, got %v / %s", scenario.want, err, got.UUID())
			}
		})
	}
	if _, err := (Command{}).MarshalJSON(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("zero command serialization: %v", err)
	}
}

func TestExecuteValidatesWholeBatchBeforeSending(t *testing.T) {
	ctx := context.Background()
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid batch reached provider")
		w.WriteHeader(500)
	})
	project, err := AddProject(op1, temp1, ProjectFields{Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	duplicateTemp, err := AddProject(op2, temp1, ProjectFields{Name: "other"})
	if err != nil {
		t.Fatal(err)
	}
	forwardRef, err := AddSection(op2, temp2, Temporary(temp1), "phase")
	if err != nil {
		t.Fatal(err)
	}
	wrongKind, err := UpdateTask(op2, Temporary(temp1), TaskFields{Description: ptr("")})
	if err != nil {
		t.Fatal(err)
	}
	tempAsReal, err := UpdateProject(op2, Existing(ResourceID(temp1)), ProjectFields{Name: "different"})
	if err != nil {
		t.Fatal(err)
	}
	oversized, err := AddProject(op1, temp1, ProjectFields{Name: strings.Repeat("a", maxForm)})
	if err != nil {
		t.Fatal(err)
	}
	formOversized, err := AddProject(op1, temp1, ProjectFields{Name: strings.Repeat("&", maxForm/2)})
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		batch []Command
		want  error
	}{
		{nil, ErrInvalid},
		{make([]Command, maxCommands+1), ErrInvalid},
		{[]Command{{}}, ErrInvalid},
		{[]Command{project, project}, ErrInvalid},
		{[]Command{project, duplicateTemp}, ErrInvalid},
		{[]Command{forwardRef, project}, ErrInvalid},
		{[]Command{project, wrongKind}, ErrInvalid},
		{[]Command{project, tempAsReal}, ErrInvalid},
		{[]Command{oversized}, ErrLimit},
		{[]Command{formOversized}, ErrLimit},
	} {
		if rec, err := c.Execute(ctx, scenario.batch...); !errors.Is(err, scenario.want) || rec != nil {
			t.Fatalf("invalid batch returned %+v, %v", rec, err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if rec, err := c.Execute(cancelled, project); !errors.Is(err, context.Canceled) || rec != nil {
		t.Fatalf("pre-canceled mutation: %+v %v", rec, err)
	}
}

func TestSyncClassifiesTransportAndHTTPFailuresWithoutWriteRetry(t *testing.T) {
	cmd, err := UpdateProject(op1, Existing("project"), ProjectFields{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name    string
		status  int
		outcome Outcome
		want    error
		delay   time.Duration
	}{
		{"rejection", 400, Rejected, nil, 0},
		{"rate limit", 429, Rejected, nil, 11 * time.Second},
		{"server failure", 500, Uncertain, nil, 0},
		{"anomalous success status", 204, Uncertain, nil, 0},
		{"unexpected redirect", 307, Uncertain, nil, 0},
		{"connection lost after command", 0, Uncertain, ErrTransport, 0},
		{"invalid JSON document", 200, Uncertain, ErrProtocol, 0},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var calls atomic.Int32
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if scenario.status == 0 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				if scenario.status == 307 {
					w.Header().Set("Location", "/redirect")
				}
				if scenario.status == 429 {
					w.Header().Set("Retry-After", "11")
				}
				w.WriteHeader(scenario.status)
				fmt.Fprint(w, fixtureToken)
			})
			rec, err := c.Execute(context.Background(), cmd)
			if calls.Load() != 1 || len(rec) != 1 || rec[0].Outcome != scenario.outcome || rec[0].UUID != op1 ||
				rec[0].RetryAfter != scenario.delay || err == nil || strings.Contains(err.Error(), fixtureToken) ||
				(scenario.want != nil && !errors.Is(err, scenario.want)) {
				t.Fatalf("write receipts: %+v, %v, times sent %d", rec, err, calls.Load())
			}
		})
	}
}

func TestSyncDetectsMissingOrContradictoryReceipts(t *testing.T) {
	a, err := AddProject(op1, temp1, ProjectFields{Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := UpdateProject(op2, Temporary(temp1), ProjectFields{Name: "updated"})
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name          string
		response      string
		first, second Outcome
		invalid       bool
	}{
		{"accepted", fmt.Sprintf(`{"sync_status":{%q:"ok",%q:"ok"},"temp_id_mapping":{%q:"opaque"}}`, op1, op2, temp1), Succeeded, Succeeded, false},
		{"missing creation mapping", fmt.Sprintf(`{"sync_status":{%q:"ok",%q:"ok"}}`, op1, op2), Uncertain, Succeeded, true},
		{"placeholder mapping", fmt.Sprintf(`{"sync_status":{%q:"ok",%q:"ok"},"temp_id_mapping":{%q:"tmp-pending"}}`, op1, op2, temp1), Uncertain, Succeeded, true},
		{"numeric mapping", fmt.Sprintf(`{"sync_status":{%q:"ok",%q:"ok"},"temp_id_mapping":{%q:123}}`, op1, op2, temp1), Uncertain, Succeeded, true},
		{"unknown command id", fmt.Sprintf(`{"sync_status":{%q:"ok",%q:"ok",%q:"ok"},"temp_id_mapping":{%q:"opaque"}}`, op1, op2, op3, temp1), Succeeded, Succeeded, true},
		{"unexpected mapping", fmt.Sprintf(`{"sync_status":{%q:"ok",%q:"ok"},"temp_id_mapping":{%q:"opaque",%q:"other"}}`, op1, op2, temp1, temp2), Succeeded, Succeeded, true},
		{"wrong status type", fmt.Sprintf(`{"sync_status":{%q:42,%q:"ok"}}`, op1, op2), Uncertain, Succeeded, true},
		{"unknown success token", fmt.Sprintf(`{"sync_status":{%q:"pending",%q:"ok"}}`, op1, op2), Uncertain, Succeeded, true},
		{"rejected with mapping", fmt.Sprintf(`{"sync_status":{%q:{"error_code":9,"error":"rejected"},%q:"ok"},"temp_id_mapping":{%q:"opaque"}}`, op1, op2, temp1), Uncertain, Succeeded, true},
		{"known command rate rejection", fmt.Sprintf(`{"sync_status":{%q:{"error":"rate","http_code":429,"error_extra":{"retry_after":6}},%q:"ok"}}`, op1, op2), Rejected, Succeeded, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			rec, err := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, scenario.response)
			}).Execute(context.Background(), a, b)
			if len(rec) != 2 || rec[0].Outcome != scenario.first || rec[1].Outcome != scenario.second ||
				(scenario.invalid && !errors.Is(err, ErrProtocol)) || (!scenario.invalid && err != nil) {
				t.Fatalf("receipts %+v / %v", rec, err)
			}
			if scenario.first == Succeeded && rec[0].ResourceID != "opaque" {
				t.Fatalf("wrong acknowledged ID: %+v", rec[0])
			}
			if scenario.first == Rejected && (rec[0].RetryAfter != 6*time.Second || rec[0].HTTPStatus != 429) {
				t.Fatalf("bad rate rejection: %+v", rec[0])
			}
		})
	}
}

func TestSyncCreateBindingsDistinguishResourceKindsAndPreserveOtherReceipts(t *testing.T) {
	const temp4 = "20000000-0000-4000-8000-000000000004"
	first, err := AddProject(op1, temp1, ProjectFields{Name: "first"})
	if err != nil {
		t.Fatal(err)
	}
	section, err := AddSection(op2, temp2, Existing("existing-project"), "section")
	if err != nil {
		t.Fatal(err)
	}
	second, err := AddProject(op3, temp3, ProjectFields{Name: "second"})
	if err != nil {
		t.Fatal(err)
	}
	third, err := AddProject(op4, temp4, ProjectFields{Name: "third"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		secondID ResourceID
		wantErr  error
		want     []CommandResult
	}{
		{"distinct by kind", "project-2", nil, []CommandResult{
			{UUID: op1, TempID: temp1, Outcome: Succeeded, ResourceID: "shared"},
			{UUID: op2, TempID: temp2, Outcome: Succeeded, ResourceID: "shared"},
			{UUID: op3, TempID: temp3, Outcome: Succeeded, ResourceID: "project-2"},
			{UUID: op4, TempID: temp4, Outcome: Succeeded, ResourceID: "project-3"},
		}},
		{"aliased projects", "shared", ErrProtocol, []CommandResult{
			{UUID: op1, TempID: temp1, Outcome: Uncertain},
			{UUID: op2, TempID: temp2, Outcome: Succeeded, ResourceID: "shared"},
			{UUID: op3, TempID: temp3, Outcome: Uncertain},
			{UUID: op4, TempID: temp4, Outcome: Succeeded, ResourceID: "project-3"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"sync_status":{%q:"ok",%q:"ok",%q:"ok",%q:"ok"},
					"temp_id_mapping":{%q:"shared",%q:"shared",%q:%q,%q:"project-3"}}`,
					op1, op2, op3, op4, temp1, temp2, temp3, tc.secondID, temp4)
			})
			got, err := c.Execute(context.Background(), first, section, second, third)
			if !errors.Is(err, tc.wantErr) || !slices.Equal(got, tc.want) {
				t.Fatalf("receipts %+v, %v; want %+v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

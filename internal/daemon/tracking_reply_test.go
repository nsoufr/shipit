package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestNativeStatusOptionalCandidateDetails(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("a", 32))
	run := tracking.RunID("run_" + strings.Repeat("b", 32))
	other := tracking.RunID("run_" + strings.Repeat("c", 32))
	for _, tc := range []struct {
		name    string
		details any
		ok      bool
	}{
		{name: "legacy", ok: true},
		{name: "complete", details: map[tracking.RunID]any{
			run: map[string]any{"adapter": "claude", "phase": "old-phase", "started_at": "2026-01-01T00:00:00Z"},
		}, ok: true},
		{name: "partial", details: map[tracking.RunID]any{
			run: map[string]any{"adapter": "codex"},
		}, ok: true},
		{name: "foreign run", details: map[tracking.RunID]any{other: map[string]any{"phase": "build"}}},
		{name: "bad adapter", details: map[tracking.RunID]any{run: map[string]any{"adapter": "fake"}}},
		{name: "bad phase", details: map[tracking.RunID]any{run: map[string]any{"phase": "bad phase"}}},
		{name: "bad time", details: map[tracking.RunID]any{run: map[string]any{"started_at": "2026-01-01T01:00:00+01:00"}}},
		{name: "extra member", details: map[tracking.RunID]any{run: map[string]any{"unexpected": "value"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := map[string]any{
				"project_id": projectOne, "task_id": task, "candidate_runs": []tracking.RunID{run},
			}
			if tc.details != nil {
				result["candidate_details"] = tc.details
			}
			wire, err := json.Marshal(map[string]any{"version": 1, "result": result})
			check(t, err)
			client, once := trackingReplyPeer(t, sessionStatus, append(wire, '\n'))
			got, err := client.NativeStatus(t.Context(), projectOne, task)
			once()
			if !tc.ok {
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("invalid reply accepted: %+v, %v", got, err)
				}
				return
			}
			check(t, err)
			encoded, err := json.Marshal(got)
			check(t, err)
			expected, err := json.Marshal(result)
			check(t, err)
			if !reflect.DeepEqual(normalizedResult(t, encoded), normalizedResult(t, expected)) {
				t.Fatalf("status changed across client decode and encode: %s; want %s", encoded, expected)
			}
		})
	}
}

func TestNativeStatusFullCandidateReply(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("a", 32))
	candidates := make([]tracking.RunID, tracking.MaxNativeCandidates)
	details := make(map[tracking.RunID]any, len(candidates))
	for i := range candidates {
		id := tracking.RunID(fmt.Sprintf("run_%032x", i))
		candidates[i] = id
		details[id] = map[string]any{
			"adapter": "claude", "phase": strings.Repeat("a", 32), "started_at": "2026-01-01T00:00:00.123456789Z",
		}
	}
	var out bytes.Buffer
	check(t, writeTrackingReply(&out, response{Version: protocolVersion, Result: map[string]any{
		"project_id": projectOne, "task_id": task, "candidate_runs": candidates,
		"candidate_details": details, "more_candidates": true,
	}}, trackingResponseLimit(sessionStatus)))
	if out.Len() <= maxFrame {
		t.Fatalf("fixture must exceed the old response limit: %d bytes", out.Len())
	}
	client, once := trackingReplyPeer(t, sessionStatus, out.Bytes())
	got, err := client.NativeStatus(t.Context(), projectOne, task)
	once()
	check(t, err)
	if !reflect.DeepEqual(got.Candidates, candidates) || !got.MoreCandidates {
		t.Fatalf("full status lost candidates: %+v", got)
	}
}

func normalizedResult(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var got map[string]any
	check(t, json.Unmarshal(raw, &got))
	return got
}

func TestTrackingResponseContract(t *testing.T) {
	id := tracking.TaskID(strings.Repeat("a", 32))
	otherID := tracking.TaskID(strings.Repeat("b", 32))
	pd := tracking.ProjectDraft{Name: "Project"}
	td := tracking.TaskDraft{Title: "Task"}
	page := tracking.PageRequest{Limit: 2}
	type call func(context.Context, Client, tracking.PageRequest) (any, error)
	for _, op := range []struct {
		method   string
		task     bool
		list     bool
		revision uint64
		zero     any
		call     call
	}{
		{projectCreate, false, false, 1, tracking.Project{}, func(ctx context.Context, c Client, _ tracking.PageRequest) (any, error) {
			return c.CreateProject(ctx, projectOne, pd)
		}},
		{projectGet, false, false, 0, tracking.Project{}, func(ctx context.Context, c Client, _ tracking.PageRequest) (any, error) {
			return c.GetProject(ctx, projectOne)
		}},
		{projectUpdate, false, false, 8, tracking.Project{}, func(ctx context.Context, c Client, _ tracking.PageRequest) (any, error) {
			return c.UpdateProject(ctx, projectOne, 7, pd)
		}},
		{projectList, false, true, 0, tracking.Page[tracking.Project]{}, func(ctx context.Context, c Client, page tracking.PageRequest) (any, error) {
			return c.ListProjects(ctx, page)
		}},
		{taskCreate, true, false, 1, tracking.Task{}, func(ctx context.Context, c Client, _ tracking.PageRequest) (any, error) {
			return c.CreateTask(ctx, projectOne, tracking.NewTask{Title: "Task"})
		}},
		{taskGet, true, false, 0, tracking.Task{}, func(ctx context.Context, c Client, _ tracking.PageRequest) (any, error) {
			return c.GetTask(ctx, projectOne, id)
		}},
		{taskUpdate, true, false, 8, tracking.Task{}, func(ctx context.Context, c Client, _ tracking.PageRequest) (any, error) {
			return c.UpdateTask(ctx, projectOne, id, 7, td)
		}},
		{taskList, true, true, 0, tracking.Page[tracking.Task]{}, func(ctx context.Context, c Client, page tracking.PageRequest) (any, error) {
			return c.ListTasks(ctx, projectOne, page)
		}},
	} {
		t.Run(op.method, func(t *testing.T) {
			record := map[string]any{
				"id": projectOne, "name": "Project", "description": "", "revision": max(op.revision, 1),
				"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z",
			}
			if op.task {
				delete(record, "name")
				record["id"] = id
				record["project_id"] = projectOne
				record["title"] = "Task"
				record["original_report"] = ""
				record["priority"] = tracking.P4
				record["labels"] = []string{}
				record["phase"] = tracking.PhaseBacklog
				record["status"] = tracking.StatusQueued
			}

			testResult := func(t *testing.T, request tracking.PageRequest, result any, valid bool) {
				t.Helper()
				wire, err := json.Marshal(map[string]any{"version": 1, "result": result})
				check(t, err)
				c, once := trackingReplyPeer(t, op.method, append(wire, '\n'))
				got, err := op.call(t.Context(), c, request)
				once()
				if valid {
					check(t, err)
					want := reflect.New(reflect.TypeOf(op.zero))
					payload, err := json.Marshal(result)
					check(t, err)
					check(t, json.Unmarshal(payload, want.Interface()))
					if !reflect.DeepEqual(got, want.Elem().Interface()) {
						t.Fatalf("result = %#v, want %#v", got, want.Elem().Interface())
					}
					return
				}
				if !reflect.DeepEqual(got, op.zero) || !errors.Is(err, ErrProtocol) ||
					errors.Is(err, ErrUncertainWrite) != (op.revision != 0) {
					t.Fatalf("result = %#v, error = %v, want zero, protocol=true, uncertain=%t", got, err, op.revision != 0)
				}
			}
			testRecord := func(t *testing.T, record map[string]any, valid bool) {
				t.Helper()
				if op.list {
					testResult(t, page, map[string]any{"items": []any{record}, "next_cursor": ""}, valid)
					return
				}
				testResult(t, page, record, valid)
			}

			type fieldCase struct {
				name, field string
				value       any
				omit, valid bool
			}
			fields := []fieldCase{
				{name: "canonical", valid: true},
				{name: "missing description", field: "description", omit: true},
				{name: "null description", field: "description"},
				{name: "non-string description", field: "description", value: 42},
				{name: "malformed id", field: "id", value: "bad"},
				{name: "zero revision", field: "revision", value: 0},
				{name: "backward timestamp", field: "updated_at", value: "2025-01-01T00:00:00Z"},
				{name: "extra record member", field: "extra", value: 0},
			}
			if op.task {
				fields = append(fields,
					fieldCase{name: "wrong project", field: "project_id", value: projectTwo},
					fieldCase{name: "undefined phase", field: "phase", value: "undefined"},
					fieldCase{name: "invalid phase status pair", field: "status", value: "running"},
					fieldCase{name: "undefined status", field: "status", value: "undefined"},
					fieldCase{name: "missing workflow field", field: "phase", omit: true},
					fieldCase{name: "null workflow field", field: "status"},
					fieldCase{name: "invalid workflow metadata", field: "external_review", value: true},
					fieldCase{name: "out of range priority", field: "priority", value: 0},
					fieldCase{name: "missing labels", field: "labels", omit: true},
					fieldCase{name: "nullable labels", field: "labels", valid: true},
					fieldCase{name: "duplicate labels", field: "labels", value: []string{"one", "one"}},
					fieldCase{name: "blank label", field: "labels", value: []string{""}},
					fieldCase{name: "label whitespace", field: "labels", value: []string{" one"}},
					fieldCase{name: "null label item", field: "labels", value: []any{nil}},
					fieldCase{name: "non-array labels", field: "labels", value: "one"},
					fieldCase{name: "ordered case-sensitive labels", field: "labels", value: []string{"one", "One"}, valid: true},
					fieldCase{name: "missing original report", field: "original_report", omit: true},
					fieldCase{name: "null original report", field: "original_report"},
					fieldCase{name: "blank title", field: "title", value: " "},
				)
				if !op.list && op.method != taskCreate {
					fields = append(fields, fieldCase{name: "wrong task id", field: "id", value: otherID})
				}
			} else {
				fields = append(fields, fieldCase{name: "blank name", field: "name", value: " "})
				if !op.list {
					fields = append(fields, fieldCase{name: "wrong project id", field: "id", value: projectTwo})
				}
			}
			if op.revision != 0 {
				fields = append(fields, fieldCase{name: "unexpected revision", field: "revision", value: op.revision + 1})
			}
			if op.revision > 1 {
				fields = append(fields, fieldCase{name: "unchanged revision", field: "revision", value: op.revision - 1})
			}
			for _, tc := range fields {
				t.Run(tc.name, func(t *testing.T) {
					item := maps.Clone(record)
					switch {
					case tc.omit:
						delete(item, tc.field)
					case tc.field != "":
						item[tc.field] = tc.value
					}
					testRecord(t, item, tc.valid)
				})
			}
			for _, tc := range []struct {
				name  string
				edit  func(map[string]any)
				valid bool
			}{
				{"missing update time", func(item map[string]any) { delete(item, "updated_at") }, false},
				{"null update time", func(item map[string]any) { item["updated_at"] = nil }, false},
				{"explicit update time", func(item map[string]any) { item["updated_at"] = "0001-01-01T00:00:00Z" }, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					item := maps.Clone(record)
					item["created_at"] = "0000-01-01T00:00:00Z"
					tc.edit(item)
					if tc.valid && op.task && op.revision <= 1 {
						testRecord(t, item, false)
						// Creation uses one instant. Reads can also return a task
						// with a later timestamp after a revision-advancing edit.
						if op.method == taskCreate {
							item["updated_at"] = item["created_at"]
						} else {
							item["revision"] = 2
						}
					}
					testRecord(t, item, tc.valid)
				})
			}
			if op.method == taskGet || op.method == taskList {
				t.Run("external QA task", func(t *testing.T) {
					item := maps.Clone(record)
					item["phase"] = tracking.PhaseQA
					item["external_review"] = true
					item["pr"] = tracking.PRRevision{Identity: "pull/42", Revision: "commit"}
					testRecord(t, item, true)
				})
			}
			if !op.list {
				return
			}

			second := maps.Clone(record)
			if op.task {
				second["id"] = otherID
			} else {
				second["id"] = projectTwo
			}
			foreign := maps.Clone(second)
			foreign["project_id"] = projectTwo
			largePage := make([]any, tracking.MaxPageSize+1)
			width := reflect.ValueOf(record["id"]).Len()
			for i := range largePage {
				item := maps.Clone(record)
				item["id"] = fmt.Sprintf("%0*x", width, i+1)
				largePage[i] = item
			}
			for _, tc := range []struct {
				name   string
				result map[string]any
				valid  bool
			}{
				{"missing cursor", map[string]any{"items": []any{record}}, false},
				{"null cursor", map[string]any{"items": []any{record}, "next_cursor": nil}, false},
				{"non-string cursor", map[string]any{"items": []any{record}, "next_cursor": 0}, false},
				{"missing items", map[string]any{"next_cursor": ""}, false},
				{"null items", map[string]any{"items": nil, "next_cursor": ""}, false},
				{"null item", map[string]any{"items": []any{nil}, "next_cursor": ""}, false},
				{"extra page member", map[string]any{"items": []any{}, "next_cursor": "", "extra": 0}, false},
				{"duplicate id", map[string]any{"items": []any{record, record}, "next_cursor": ""}, false},
				{"out of order ids", map[string]any{"items": []any{second, record}, "next_cursor": ""}, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					testResult(t, page, tc.result, tc.valid)
				})
			}
			if op.task {
				t.Run("mixed project ids", func(t *testing.T) {
					testResult(t, page, map[string]any{"items": []any{record, foreign}, "next_cursor": ""}, false)
				})
			}

			const cursor, next = "opaque cursor ξ", "opaque cursor é"
			for _, tc := range []struct {
				name         string
				limit, count int
				next         string
				valid        bool
			}{
				{"exceeds requested limit", 1, 2, "", false},
				{"exceeds default limit", 0, tracking.DefaultPageSize + 1, "", false},
				{"exceeds maximum limit", tracking.MaxPageSize, tracking.MaxPageSize + 1, "", false},
				{"repeats cursor", 1, 1, cursor, false},
				{"empty page with cursor", 1, 0, next, false},
				{"short page with cursor", 2, 1, next, false},
				{"short default page with cursor", 0, tracking.DefaultPageSize - 1, next, false},
				{"empty final page", 1, 0, "", true},
				{"short final page", 2, 1, "", true},
				{"full page with cursor", 1, 1, next, true},
				{"full default page with cursor", 0, tracking.DefaultPageSize, next, true},
				{"full maximum page with cursor", tracking.MaxPageSize, tracking.MaxPageSize, next, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					request := tracking.PageRequest{Limit: tc.limit, Cursor: cursor}
					testResult(t, request, map[string]any{"items": largePage[:tc.count], "next_cursor": tc.next}, tc.valid)
				})
			}
		})
	}
}

func TestTrackingListsRejectInvalidArgumentsBeforeConnecting(t *testing.T) {
	client := Client{RuntimeDir: t.TempDir()}
	for _, limit := range []int{-1, tracking.MaxPageSize + 1} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			page := tracking.PageRequest{Limit: limit}
			projects, err := client.ListProjects(t.Context(), page)
			wantError(t, err, tracking.ErrInvalid)
			if projects.Items != nil || projects.NextCursor != "" {
				t.Fatalf("invalid project list returned %+v", projects)
			}
			tasks, err := client.ListTasks(t.Context(), projectOne, page)
			wantError(t, err, tracking.ErrInvalid)
			if tasks.Items != nil || tasks.NextCursor != "" {
				t.Fatalf("invalid task list returned %+v", tasks)
			}
		})
	}
	tasks, err := client.ListTasks(t.Context(), "bad", tracking.PageRequest{})
	wantError(t, err, tracking.ErrInvalid)
	if tasks.Items != nil || tasks.NextCursor != "" {
		t.Fatalf("invalid task owner returned %+v", tasks)
	}
}

func TestTrackingUpdateCannotAcknowledgeRevisionOverflow(t *testing.T) {
	for _, method := range []string{projectUpdate, taskUpdate} {
		t.Run(method, func(t *testing.T) {
			const at = "2026-01-01T00:00:00Z"
			id := tracking.TaskID(strings.Repeat("a", 32))
			result := any(tracking.Project{ID: projectOne, Name: "Project", Revision: 1})
			if method == taskUpdate {
				result = tracking.Task{ID: id, ProjectID: projectOne, Title: "Task", Priority: tracking.P4,
					Phase: tracking.PhaseBacklog, Status: tracking.StatusQueued, Revision: 1}
			}
			record, err := json.Marshal(result)
			check(t, err)
			var fields map[string]any
			check(t, json.Unmarshal(record, &fields))
			fields["created_at"], fields["updated_at"] = at, at
			wire, err := json.Marshal(map[string]any{"version": 1, "result": fields})
			check(t, err)
			c, once := trackingReplyPeer(t, method, append(wire, '\n'))
			if method == projectUpdate {
				got, err := c.UpdateProject(t.Context(), projectOne, math.MaxUint64, tracking.ProjectDraft{Name: "Project"})
				if got != (tracking.Project{}) || !errors.Is(err, ErrProtocol) || !errors.Is(err, ErrUncertainWrite) {
					t.Fatalf("overflow update = %+v, %v", got, err)
				}
			} else {
				got, err := c.UpdateTask(t.Context(), projectOne, id, math.MaxUint64, tracking.TaskDraft{Title: "Task"})
				if !reflect.DeepEqual(got, tracking.Task{}) || !errors.Is(err, ErrProtocol) || !errors.Is(err, ErrUncertainWrite) {
					t.Fatalf("overflow update = %+v, %v", got, err)
				}
			}
			once()
		})
	}
}

func trackingReplyPeer(t *testing.T, method string, wire []byte) (Client, func()) {
	t.Helper()
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0600)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
			done <- err
			return
		}
		frame, err := bufio.NewReader(conn).ReadBytes('\n')
		if err == nil {
			var req request
			err = json.Unmarshal(frame, &req)
			if err == nil && (req.Version != protocolVersion || req.Method != method) {
				err = errors.New("unexpected peer fixture request")
			}
		}
		if err == nil {
			_, err = conn.Write(wire)
		}
		done <- err
	}()
	return Client{RuntimeDir: cfg.RuntimeDir}, func() {
		t.Helper()
		check(t, <-done)
		check(t, listener.SetDeadline(time.Now().Add(2*time.Millisecond)))
		extra, err := listener.AcceptUnix()
		if err == nil {
			extra.Close()
			t.Fatal("client attempted the call again")
		}
		wantError(t, err, os.ErrDeadlineExceeded)
	}
}

func TestNativeStatusReleasedRunsReply(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("a", 32))
	runs := func(prefix int) ([]tracking.RunID, map[tracking.RunID]any) {
		ids := make([]tracking.RunID, tracking.MaxNativeCandidates)
		details := make(map[tracking.RunID]any, len(ids))
		for i := range ids {
			ids[i] = tracking.RunID(fmt.Sprintf("run_%d%031x", prefix, i))
			details[ids[i]] = map[string]any{
				"adapter": "claude", "phase": strings.Repeat("a", 32), "started_at": "2026-01-01T00:00:00.123456789Z",
			}
		}
		return ids, details
	}
	candidates, details := runs(1)
	released, releasedDetails := runs(2)
	for id, value := range releasedDetails {
		details[id] = value
	}
	// A full window of both selectable and released runs fits one reply.
	var out bytes.Buffer
	check(t, writeTrackingReply(&out, response{Version: protocolVersion, Result: map[string]any{
		"project_id": projectOne, "task_id": task, "candidate_runs": candidates, "candidate_details": details,
		"more_candidates": true, "released_runs": released, "more_released": true,
	}}, trackingResponseLimit(sessionStatus)))
	client, once := trackingReplyPeer(t, sessionStatus, out.Bytes())
	got, err := client.NativeStatus(t.Context(), projectOne, task)
	once()
	check(t, err)
	if !reflect.DeepEqual(got.Released, released) || !got.MoreReleased || !reflect.DeepEqual(got.Candidates, candidates) ||
		len(got.CandidateDetails) != 2*tracking.MaxNativeCandidates {
		t.Fatalf("full status lost released runs: %+v", got)
	}

	// A run cannot be both selectable and released.
	wire, err := json.Marshal(map[string]any{"version": 1, "result": map[string]any{
		"project_id": projectOne, "task_id": task, "candidate_runs": candidates[:1], "released_runs": candidates[:1],
	}})
	check(t, err)
	client, once = trackingReplyPeer(t, sessionStatus, append(wire, '\n'))
	_, err = client.NativeStatus(t.Context(), projectOne, task)
	once()
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("contradictory released reply accepted: %v", err)
	}
}

func TestNativeStatusRequiresConsistentProcessAndOutcome(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("a", 32))
	run := tracking.RunID("run_" + strings.Repeat("b", 32))
	for _, state := range []tracking.DaemonRunState{tracking.DaemonRunRunning, tracking.DaemonRunUncertain} {
		for _, outcome := range []tracking.RunOutcome{"", tracking.RunReported, tracking.RunFailed, tracking.RunTimedOut} {
			t.Run(string(state)+"/"+string(outcome), func(t *testing.T) {
				status := tracking.NativeStatus{ProjectID: projectOne, TaskID: task, Candidates: []tracking.RunID{},
					History: []tracking.RunID{run}, CandidateDetails: map[tracking.RunID]tracking.NativeCandidateDetails{
						run: {Adapter: "codex", State: state, Outcome: outcome},
					}}
				var out bytes.Buffer
				check(t, writeTrackingReply(&out, response{Version: protocolVersion, Result: status}, trackingResponseLimit(sessionStatus)))
				client, done := trackingReplyPeer(t, sessionStatus, out.Bytes())
				got, err := client.NativeStatus(t.Context(), projectOne, task)
				done()
				if outcome == "" {
					check(t, err)
					if !reflect.DeepEqual(status, got) {
						t.Fatalf("reply lost process state: %+v", got)
					}
				} else if !errors.Is(err, ErrProtocol) {
					t.Fatalf("accepted terminal outcome %q for %s: %+v, %v", outcome, state, got, err)
				}
			})
		}
	}
}

func TestNativeStatusAcceptsFullDisplayOnlyWindow(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("a", 32))
	status := tracking.NativeStatus{ProjectID: projectOne, TaskID: task, CandidateDetails: map[tracking.RunID]tracking.NativeCandidateDetails{},
		MoreCandidates: true, MoreReleased: true, MoreHistory: true}
	for i := range tracking.MaxNativeCandidates {
		for window, ids := range []*[]tracking.RunID{&status.Candidates, &status.Released, &status.History} {
			id := tracking.RunID(fmt.Sprintf("run_%d%031x", window, i))
			*ids = append(*ids, id)
			details := tracking.NativeCandidateDetails{Adapter: "codex", Phase: tracking.Phase(strings.Repeat("p", 32)),
				StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC), Manual: true,
				Outcome: tracking.RunFailed, Attempt: 11, Limit: 11, Reason: strings.Repeat("x", tracking.MaxRunReason)}
			if window == 2 {
				details.State = tracking.DaemonRunUnavailable
			}
			status.CandidateDetails[id] = details
		}
	}
	var out bytes.Buffer
	check(t, writeTrackingReply(&out, response{Version: protocolVersion, Result: status}, trackingResponseLimit(sessionStatus)))
	client, done := trackingReplyPeer(t, sessionStatus, out.Bytes())
	got, err := client.NativeStatus(t.Context(), projectOne, task)
	done()
	check(t, err)
	if !reflect.DeepEqual(status, got) {
		t.Fatal("full status windows lost data")
	}
}

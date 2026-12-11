package todoist

import (
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func moveFixtureCard(t *testing.T, b *Backend, task tracking.Task, phase tracking.Phase, status tracking.Status) tracking.CardReceipt {
	t.Helper()
	view := tracking.FlowView{ProjectID: task.ProjectID, Definition: flow.Default()}
	moved, err := b.local.UpdateCard(view, task.ID, task.Revision, tracking.CardUpdate{
		Actor: "fixture", Phase: phase, Status: status,
	}, false)
	checkBackend(t, err)
	return moved
}

func backendFixture(t *testing.T) (*Backend, connection, []byte) {
	t.Helper()
	return backendFixtureAt(t, filepath.Join(t.TempDir(), "tracking.db"))
}

func backendFixtureAt(t *testing.T, path string) (*Backend, connection, []byte) {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	clock := func() time.Time { return time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC) }
	local := tracking.NewLocal(db, clock)
	id := project.ID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if _, err := local.CreateProject(id, tracking.ProjectDraft{Name: "Fixture"}); err != nil {
		t.Fatal(err)
	}
	backend := NewBackend(db, local, nil, clock, nil)
	setup := Setup{RemoteProject: "remote-project", Sections: map[tracking.Phase]ResourceID{
		tracking.PhaseBacklog: "backlog", tracking.PhaseShaping: "shaping", tracking.PhaseBuild: "build",
		tracking.PhaseQA: "qa", tracking.PhaseShip: "ship", tracking.PhaseTAD: "tad",
	}}
	if err := backend.Bind(id, setup); err != nil {
		t.Fatal(err)
	}
	row, raw, err := backend.readConnection(id)
	if err != nil {
		t.Fatal(err)
	}
	row.Ready, row.Account, row.ScanCursor = true, "actor-opaque", startScan
	if err := backend.saveConnection(raw, row, "test-verified"); err != nil {
		t.Fatal(err)
	}
	row, raw, err = backend.readConnection(id)
	if err != nil {
		t.Fatal(err)
	}
	return backend, row, raw
}

func TestTodoistBackendPlansLocalCreateBeforeWriting(t *testing.T) {
	b, row, raw := backendFixture(t)
	task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Original report"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.export(t.Context(), nil, row, raw); err != nil {
		t.Fatalf("plan: %T %v", err, err)
	}
	row, _, err = b.readConnection(row.Project)
	if err != nil || row.Active == "" {
		t.Fatalf("plan missing: %+v, %v", row, err)
	}
	entry, wire, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
	if err != nil || wire == nil || entry.Task != task.ID || entry.State != pending {
		t.Fatalf("durable operation = %s; %T %v", wire, err, err)
	}
	cmd, err := entry.Entries[0].command()
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(cmd.wire), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["type"] != "item_add" || payload["uuid"] != string(entry.Entries[0].UUID) {
		t.Fatalf("unexpected payload: %+v", payload)
	}
}

func TestTodoistBackendAgedCreateAndExplicitMapping(t *testing.T) {
	b, row, raw := backendFixture(t)
	task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Durable original"})
	checkBackend(t, err)
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	op, before, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
	checkBackend(t, err)
	op.FirstAttempt, op.Attempts, op.State = b.now().Add(-uuidWindow), 1, uncertain
	write := tracking.TodoistReplicaChange{Conditions: []store.Condition{{Namespace: row.journalNamespace(), Key: op.ID, Expected: before}}}
	write.Put(row.journalNamespace(), op.ID, op)
	write.Put(row.unresolvedNamespace(), op.ID, row.Generation)
	checkBackend(t, b.commit(row, "persisted-fixture-attempt", write))

	checkBackend(t, b.reconcile(t.Context(), nil, row, raw))

	current, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if current.Active != "" || current.Blocked != op.ID || current.State != uncertain {
		t.Fatalf("aged operation was not fenced: %+v", current)
	}
	if err := b.MapCreation(row.Project, newUUID(), op.ID, "opaque-map"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale mapping accepted: %v", err)
	}
	checkBackend(t, b.MapCreation(row.Project, row.Generation, op.ID, "opaque-map"))
	current, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	observed := fixtureRemote("opaque-map", row.RemoteProject, "", false)
	provider := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/opaque-map" {
			t.Error("unexpected mapping request", r.Method, r.URL.Path)
		}
		_, _ = w.Write(observed)
	})
	checkBackend(t, b.mapCreation(t.Context(), provider, current, raw))
	link, _, err := b.taskByLocal(row, task.ID)
	checkBackend(t, err)
	history, _, err := readRow[operation](b.db, row.journalNamespace(), op.ID)
	checkBackend(t, err)
	if link.Remote != "opaque-map" || history.State != "observed" || history.Mapped != link.Remote ||
		history.Attempts != 1 || history.Entries[0].UUID != op.Entries[0].UUID || history.Entries[0].Receipt.Outcome != "" {
		t.Fatalf("mapping altered history: %+v %+v", link, history)
	}
	commitTaskDelta(t, b, row.Project, observed)
	readback, _, err := b.taskByLocal(row, task.ID)
	checkBackend(t, err)
	if readback.Remote != link.Remote || !readback.Managed || string(readback.First) != string(observed) || string(readback.Latest) != string(observed) {
		t.Fatalf("first provider readback replaced the mapped identity: %+v", readback)
	}
}

func TestTodoistBackendSupersededPreparedCreate(t *testing.T) {
	b, row, raw := backendFixture(t)
	task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Original intent"})
	checkBackend(t, err)
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	_, err = b.local.UpdateTask(row.Project, task.ID, task.Revision, tracking.TaskDraft{Title: "Replacement intent", Priority: tracking.P2})
	checkBackend(t, err)
	checkBackend(t, b.dispatchOperation(t.Context(), nil, row, raw))
	ops, err := b.Operations(row.Project, "")
	checkBackend(t, err)
	if len(ops.Operations) != 1 || ops.Operations[0].State != superseded || ops.Operations[0].Attempts != 0 {
		t.Fatalf("stale prepared command remained sendable: %+v", ops)
	}
}

func TestTodoistBackendMalformedDeltaAndQuarantine(t *testing.T) {
	b, row, raw := backendFixture(t)
	active := false
	changes := delta{Token: "following-opaque-token", Full: &active, Tasks: []jsontext.Value{
		fixtureRemote("correct", row.RemoteProject, "", false),
		jsontext.Value(`{"id":"invalid","project_id":"remote-project","is_deleted":false}`),
	}}
	bad := changes
	bad.Tasks = append(slices.Clone(changes.Tasks), changes.Tasks[0])
	if err := b.stageChanges(row, raw, bad); !errors.Is(err, ErrProtocol) {
		t.Fatalf("duplicate delta: %v", err)
	}
	current, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if current.Token != "" {
		t.Fatal("invalid batch advanced the cursor")
	}
	checkBackend(t, b.stageChanges(row, raw, changes))
	for range 2 {
		row, raw, err = b.readConnection(row.Project)
		checkBackend(t, err)
		checkBackend(t, b.applyPending(row, raw))
	}
	current, _, err = b.readConnection(row.Project)
	checkBackend(t, err)
	page, err := b.local.ListTasks(row.Project, tracking.PageRequest{})
	checkBackend(t, err)
	issues, _, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	if current.Token != changes.Token || current.Pending != "" || len(page.Items) != 1 || len(issues) != 1 ||
		issues[0].Reason != "unprocessed provider change" || issues[0].Inbox == "" {
		t.Fatalf("cursor/processed records/quarantine: %+v %+v %+v", current, page, issues)
	}
}

func TestTodoistBackendPartialReceiptsAreNotAtomicRemoteWrites(t *testing.T) {
	b, row, raw := backendFixture(t)
	wire := fixtureRemote("partial-task", row.RemoteProject, "", false)
	id, err := identity(wire)
	checkBackend(t, err)
	write, err := b.observeTask(row, id, wire)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "import-fixture", write))
	binding, _, err := b.taskByRemote(row, id.ID)
	checkBackend(t, err)
	task, graph, checks, err := b.local.TodoistTaskSource(row.Project, binding.Local)
	checkBackend(t, err)
	section := row.Sections[tracking.PhaseBuild]
	move, err := MoveTask(OperationID(newUUID()), Existing(id.ID), Location{Section: Existing(section)})
	checkBackend(t, err)
	title := "Updated title"
	edit, err := UpdateTask(OperationID(newUUID()), Existing(id.ID), TaskFields{Content: &title})
	checkBackend(t, err)
	target := binding.Position
	target.Section = section
	op := operation{Task: task.ID, Revision: task.Revision, Source: graphSource(graph), Position: target, Baseline: tracking.TaskDraft{Title: title}}
	checkBackend(t, b.plan(row, raw, op, checks, move, edit))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	var requests [][]jsonv1.RawMessage
	var requestsMu sync.Mutex
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		var sent []jsonv1.RawMessage
		if err := jsonv1.Unmarshal([]byte(r.Form.Get("commands")), &sent); err != nil {
			t.Error(err)
			return
		}
		requestsMu.Lock()
		requests = append(requests, sent)
		count := len(requests)
		requestsMu.Unlock()
		if count == 1 {
			fmt.Fprintf(w, `{"sync_status":{%q:"ok",%q:{"error_code":98,"http_code":429,"error":"rate limited","error_extra":{"retry_after":90}}}}`, move.UUID(), edit.UUID())
			return
		}
		fmt.Fprintf(w, `{"sync_status":{%q:"ok"}}`, edit.UUID())
	})
	checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
	page, err := b.Operations(row.Project, "")
	checkBackend(t, err)
	after, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if len(page.Operations) != 1 || page.Operations[0].Commands[0].Outcome != Succeeded ||
		page.Operations[0].Commands[1].Outcome != Rejected || after.Problem != "rate-limit" || after.NextAt != b.now().Add(90*time.Second) {
		t.Fatalf("partial receipt or command delay lost: %+v %+v", page, after)
	}
	checkBackend(t, b.Request(row.Project, true))
	after, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if !after.NextAt.After(b.now()) {
		t.Fatal("manual retry bypassed provider delay")
	}
	checkBackend(t, b.dispatchOperation(t.Context(), client, after, raw))
	requestsMu.Lock()
	defer requestsMu.Unlock()
	if len(requests) != 2 || len(requests[0]) != 2 || len(requests[1]) != 1 || string(requests[0][1]) != string(requests[1][0]) {
		t.Fatalf("retry replayed a settled sibling or changed command: %+v", requests)
	}
	page, err = b.Operations(row.Project, "")
	checkBackend(t, err)
	if page.Operations[0].State != confirmed || page.Operations[0].Attempts != 2 || page.Operations[0].FirstAttempt != b.now() {
		t.Fatalf("partial retry unresolved: %+v", page)
	}
}

func fixtureRemote(id ResourceID, scope ResourceID, parent ResourceID, checked bool) jsontext.Value {
	var parentID *ResourceID
	if parent != "" {
		parentID = &parent
	}
	encoded, _ := json.Marshal(map[string]any{"id": id, "project_id": scope, "parent_id": parentID, "section_id": "backlog",
		"content": "Fixture report", "description": "Original report", "checked": checked, "is_deleted": false,
		"labels": []string{"shipit-status-v1-queued"}, "priority": 4})
	return encoded
}

func backendProvider(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient("synthetic-fixture-token", server.URL)
	checkBackend(t, err)
	return client
}

func checkBackend(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestTodoistBackendOutboundBatchesAndProjectionGaps(t *testing.T) {
	for _, scenario := range []string{"content", "placement", "native parent", "physical parent", "not found", "late remote edit", "labels"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			parentID := ResourceID("")
			if scenario == "native parent" {
				parentID = "existing-parent"
				importFixtureTask(t, b, row, fixtureRemote(parentID, row.RemoteProject, "", false))
			}
			wire := fixtureRemote("outbound", row.RemoteProject, parentID, false)
			binding := importFixtureTask(t, b, row, wire)
			task, err := b.local.GetTask(row.Project, binding.Local)
			checkBackend(t, err)
			want := "Local replacement"
			draft := localDraft(task)
			draft.Title = want
			if scenario == "labels" {
				draft.Labels = []string{"independent-label"}
			}
			if scenario == "placement" || scenario == "native parent" || scenario == "physical parent" {
				task = moveFixtureCard(t, b, task, tracking.PhaseShaping, tracking.StatusQueued).Task
			} else {
				task, err = b.local.UpdateTask(row.Project, task.ID, task.Revision, draft)
				checkBackend(t, err)
			}
			client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/tasks/outbound":
					switch scenario {
					case "not found":
						http.NotFound(w, r)
					case "late remote edit":
						_, _ = w.Write(changeFixtureTask(t, wire, "content", "Conflicting remote edit"))
					default:
						_, _ = w.Write(wire)
					}
				case "/api/v1/tasks/existing-parent":
					_, _ = w.Write(fixtureRemote(parentID, row.RemoteProject, "", false))
				case "/api/v1/tasks":
					items := []jsonv1.RawMessage{jsonv1.RawMessage(wire)}
					if scenario == "physical parent" {
						items = append(items, jsonv1.RawMessage(fixtureRemote("remaining-child", row.RemoteProject, "outbound", false)))
					}
					checkBackend(t, jsonv1.NewEncoder(w).Encode(map[string]any{"results": items, "next_cursor": nil}))
				case "/api/v1/sync":
					if err := r.ParseForm(); err != nil {
						t.Error(err)
						return
					}
					var commands []struct {
						UUID string `json:"uuid"`
						Type string `json:"type"`
					}
					if err := jsonv1.Unmarshal([]byte(r.Form.Get("commands")), &commands); err != nil || len(commands) != 1 {
						t.Error("invalid wire", err)
						return
					}
					expected := "item_update"
					if scenario == "placement" {
						expected = "item_move"
					}
					if commands[0].Type != expected {
						t.Error("projection emitted the wrong scope", commands)
					}
					_, _ = fmt.Fprintf(w, `{"sync_status":{%q:"ok"}}`, commands[0].UUID)
				default:
					http.NotFound(w, r)
				}
			})
			current, graph, checks, err := b.local.TodoistTaskSource(row.Project, task.ID)
			checkBackend(t, err)
			selected, err := b.exportTask(t.Context(), client, row, raw, current, graph, binding, checks)
			checkBackend(t, err)
			if !selected {
				t.Fatal("expected one local reconciliation outcome")
			}
			after, raw, err := b.readConnection(row.Project)
			checkBackend(t, err)
			switch scenario {
			case "content", "labels", "placement":
				if after.Active == "" {
					t.Fatal("mutation wasn't frozen before send")
				}
				checkBackend(t, b.dispatchOperation(t.Context(), client, after, raw))
				latest, _, err := b.taskByLocal(after, task.ID)
				checkBackend(t, err)
				if scenario == "placement" && latest.Position.Section != "shaping" || scenario != "placement" && latest.Base.Title != want {
					t.Fatalf("acknowledged projection wasn't retained: %+v", latest)
				}
			default:
				issues, _, err := b.Issues(row.Project, "")
				checkBackend(t, err)
				if after.Active != "" || len(issues) != 1 || issues[0].Task != task.ID {
					t.Fatalf("unrepresentable/contended write wasn't blocked: %+v %+v", after, issues)
				}
			}
		})
	}
}

func TestTodoistBackendVersionedContentResolution(t *testing.T) {
	for _, decision := range []string{"project-local", "adopt-content", "acknowledge"} {
		t.Run(decision, func(t *testing.T) {
			b, row, _ := backendFixture(t)
			wire := fixtureRemote("edited", row.RemoteProject, "", false)
			link := importFixtureTask(t, b, row, wire)
			task, err := b.local.GetTask(row.Project, link.Local)
			checkBackend(t, err)
			task, err = b.local.UpdateTask(row.Project, task.ID, task.Revision, tracking.TaskDraft{Title: "Local choice", Description: task.Description, Priority: task.Priority})
			checkBackend(t, err)
			change := changeFixtureTask(t, wire, "content", "Provider choice")
			id, err := identity(change)
			checkBackend(t, err)
			write, err := b.observeTask(row, id, change)
			checkBackend(t, err)
			checkBackend(t, b.commit(row, "observed-fixture-content", write))
			items, _, err := b.Issues(row.Project, "")
			checkBackend(t, err)
			if len(items) != 1 || items[0].Reason != conflictContent || items[0].TaskRevision != task.Revision {
				t.Fatalf("conflict not observed: %+v", items)
			}
			checkBackend(t, b.Resolve(row.Project, items[0].ID, items[0].Version, decision))
			if err := b.Resolve(row.Project, items[0].ID, items[0].Version, decision); !errors.Is(err, tracking.ErrConflict) {
				t.Fatalf("reused decision accepted: %v", err)
			}
			finished, err := b.local.GetTask(row.Project, task.ID)
			checkBackend(t, err)
			want := "Local choice"
			if decision == "adopt-content" {
				want = "Provider choice"
			}
			if finished.Title != want || finished.OriginalReport != task.OriginalReport || finished.Phase != tracking.PhaseBacklog || finished.DecisionVersion != 0 {
				t.Fatalf("content decision altered workflow/original: %+v", finished)
			}
		})
	}
}

func importFixtureTask(t *testing.T, b *Backend, row connection, wire jsontext.Value) taskBinding {
	t.Helper()
	id, err := identity(wire)
	checkBackend(t, err)
	write, err := b.observeTask(row, id, wire)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "fixture-intake", write))
	link, _, err := b.taskByRemote(row, id.ID)
	checkBackend(t, err)
	if link.Local == "" {
		t.Fatal("fixture task was not bound")
	}
	return link
}

func changeFixtureTask(t *testing.T, wire jsontext.Value, field string, value any) jsontext.Value {
	t.Helper()
	var fields map[string]any
	checkBackend(t, jsonv1.Unmarshal(wire, &fields))
	fields[field] = value
	encoded, err := jsonv1.Marshal(fields)
	checkBackend(t, err)
	return encoded
}

func TestTodoistBackendSetupVisibilityAndSweepFences(t *testing.T) {
	b, row, raw := backendFixture(t)
	missing := project.ID(strings.Repeat("e", 64))
	if _, err := b.Status(missing, "local"); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("unknown status: %v", err)
	}
	if err := b.Bind(missing, row.Setup); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("unregistered bind: %v", err)
	}
	if err := b.Request(missing, false); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("unknown request: %v", err)
	}
	if err := b.Bind(row.Project, row.Setup); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("binding replaced without detach: %v", err)
	}
	if err := b.Unbind(row.Project, newUUID()); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale unbind: %v", err)
	}
	for _, setup := range []Setup{{Sections: row.Sections}, {RemoteProject: row.RemoteProject, Sections: map[tracking.Phase]ResourceID{"Unknown Phase": "unknown"}},
		{RemoteProject: row.RemoteProject, Sections: row.Sections, Origin: "https://example.invalid"}} {
		if err := b.Bind(row.Project, setup); !errors.Is(err, tracking.ErrInvalid) {
			t.Fatalf("invalid setup: %v", err)
		}
	}
	row.Ready, row.Account, row.ScanCursor = false, "", ""
	checkBackend(t, b.saveConnection(raw, row, "setup-fixture-reset"))
	row, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	var mode atomic.Int32
	sectionIDs, remoteID := row.Sections, row.RemoteProject
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sync":
			switch mode.Load() {
			case 1:
				_, _ = io.WriteString(w, `{"user":{"id":7}}`)
			case 2:
				w.Header().Set("Retry-After", "125")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			case 3:
				_, _ = io.WriteString(w, `{"user":{"id":"different-actor"}}`)
			default:
				_, _ = io.WriteString(w, `{"user":{"id":"actor-opaque"}}`)
			}
		case "/api/v1/projects/remote-project":
			switch mode.Load() {
			case 4:
				http.NotFound(w, r)
			case 5:
				_, _ = io.WriteString(w, `{"id":"remote-project","name":"Fixture","is_deleted":false}`)
			case 6:
				_, _ = io.WriteString(w, `{"id":"remote-project","name":"Fixture","is_archived":true,"is_deleted":false}`)
			default:
				_, _ = io.WriteString(w, `{"id":"remote-project","name":"Fixture","is_archived":false,"is_deleted":false}`)
			}
		case "/api/v1/sections":
			if mode.Load() == 7 {
				http.NotFound(w, r)
				return
			}
			rows := make([]map[string]any, 0, len(sectionIDs))
			for phase, id := range sectionIDs {
				name := PhaseSectionName(phase)
				if mode.Load() == 8 {
					name = "wrong section"
				}
				rows = append(rows, map[string]any{"id": id, "project_id": remoteID, "name": name, "is_archived": false, "is_deleted": false})
			}
			if err := jsonv1.NewEncoder(w).Encode(map[string]any{"results": rows, "next_cursor": nil}); err != nil {
				t.Error(err)
			}
		default:
			http.NotFound(w, r)
		}
	})
	b.client = func(context.Context, string) (*Client, error) { return client, nil }
	for _, test := range []struct {
		mode    int32
		problem string
	}{
		{1, "provider-response"}, {2, "rate-limit"}, {4, "provider-http"}, {5, "provider-response"}, {6, "binding"}, {7, "provider-http"}, {8, "binding"},
	} {
		mode.Store(test.mode)
		checkBackend(t, b.advance(t.Context(), row, raw))
		after, afterRaw, err := b.readConnection(row.Project)
		checkBackend(t, err)
		if after.Ready || after.Problem != test.problem || !after.NextAt.After(b.now()) {
			t.Fatalf("setup lied: %+v", after)
		}
		if test.mode == 2 && after.NextAt.Before(b.now().Add(125*time.Second)) {
			t.Fatalf("rate delay was shortened: %+v", after)
		}
		checkBackend(t, b.saveConnection(afterRaw, row, "fixture-next-attempt"))
		row, raw, err = b.readConnection(row.Project)
		checkBackend(t, err)
	}
	mode.Store(0)
	checkBackend(t, b.advance(t.Context(), row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if !row.Ready || row.Account != "actor-opaque" {
		t.Fatalf("authorized binding was not activated: %+v", row)
	}
	if err := b.setup(t.Context(), client, row, raw, "different-actor"); !errors.Is(err, GapBinding) {
		t.Fatalf("different account reused scope: %v", err)
	}
	mode.Store(3)
	rotated, err := NewClient("rotated-synthetic-token", client.origin.String())
	checkBackend(t, err)
	b.client = func(context.Context, string) (*Client, error) { return rotated, nil }
	checkBackend(t, b.advance(t.Context(), row, raw))
	status, err := b.Status(row.Project, "todoist")
	checkBackend(t, err)
	if status.Effective != "todoist" || status.Problem != "account-mismatch" {
		t.Fatalf("verified scope not fenced: %+v", status)
	}
	mode.Store(0)
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	row.Invalid = true
	checkBackend(t, b.reconcile(t.Context(), client, row, raw))
	row, _, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if row.Invalid {
		t.Fatal("verified binding did not clear the gap")
	}

	for i := 1; i < 20; i++ {
		id := project.ID(fmt.Sprintf("%064x", i))
		_, err := b.local.CreateProject(id, tracking.ProjectDraft{Name: "Scanned project"})
		checkBackend(t, err)
		checkBackend(t, b.Bind(id, row.Setup))
	}
	b.client = func(context.Context, string) (*Client, error) { return nil, ErrCredential }
	cursor, err := b.Sweep(t.Context(), "")
	checkBackend(t, err)
	if cursor == "" {
		t.Fatal("sweep lost page continuation")
	}
	next, err := b.Sweep(t.Context(), cursor)
	checkBackend(t, err)
	if next != "" {
		t.Fatal("final sweep page did not finish")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.Sweep(cancelled, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan: %v", err)
	}
	checkBackend(t, b.Unbind(row.Project, row.Generation))
	status, err = b.Status(row.Project, "todoist")
	checkBackend(t, err)
	if status.Effective != "" || status.Setup != pending {
		t.Fatalf("unverified config has working transport: %+v", status)
	}
}

func TestTodoistBackendMalformedSyncRead(t *testing.T) {
	for _, test := range []struct {
		token, body string
		status      int
	}{
		{"", `{"sync_token":"new","full_sync":false}`, 200},
		{"", `{"sync_token":"new","full_sync":true,"items":[]}`, 200},
		{"opaque", `{"sync_token":"*","full_sync":false}`, 200},
		{"opaque", `{"sync_token":"new"}`, 200},
		{"opaque", `{"sync_token":31,"full_sync":false}`, 200},
		{"opaque", `{"malformed":`, 200},
		{"opaque", "unavailable", 503},
	} {
		client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			token := test.token
			if token == "" {
				token = "*"
			}
			if got := r.Form.Get("sync_token"); got != token {
				t.Error("cursor changed")
			}
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.body)
		})
		if got, err := client.changes(t.Context(), test.token); err == nil || got.Token != "" {
			t.Fatalf("malformed response accepted: %+v %v", got, err)
		}
	}
}

func TestTodoistBackendOriginalCommentAndMapping(t *testing.T) {
	b, row, raw := backendFixture(t)
	link := importFixtureTask(t, b, row, fixtureRemote("comment-owner", row.RemoteProject, "", false))
	for i := 1; i < 12; i++ {
		_, err := b.local.AddComment(row.Project, link.Local, tracking.CommentDraft{Body: fmt.Sprintf("Original note %d", i)})
		checkBackend(t, err)
	}
	task, graph, checks, err := b.local.TodoistTaskSource(row.Project, link.Local)
	checkBackend(t, err)
	selected, err := b.exportNotes(row, raw, task, graph, link, checks)
	checkBackend(t, err)
	if !selected {
		t.Fatal("local comment not journaled")
	}
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	remote := ResourceID("opaque-note")
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tasks/comment-owner":
			_, _ = w.Write(fixtureRemote("comment-owner", row.RemoteProject, "", false))
		case "/api/v1/sync":
			http.Error(w, "response unavailable", http.StatusServiceUnavailable)
		case "/api/v1/comments":
			if r.URL.Query().Get("task_id") != string(link.Remote) {
				t.Error("comment owner scope changed")
			}
			_, _ = io.WriteString(w, `{"results":[{"id":"opaque-note","content":"Original note","is_deleted":false}],"next_cursor":null}`)
		default:
			http.NotFound(w, r)
		}
	})
	checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
	after, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	status, err := b.Status(row.Project, "local")
	checkBackend(t, err)
	if status.Sync != uncertain {
		t.Fatalf("transport failure not visible: %+v", status)
	}
	checkBackend(t, b.MapCreation(row.Project, row.Generation, after.Active, remote))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	checkBackend(t, b.reconcile(t.Context(), client, row, raw))
	items, err := b.Operations(row.Project, "")
	checkBackend(t, err)
	if len(items.Operations) != 1 || items.Operations[0].Mapped != remote || items.Operations[0].Comment == "" {
		t.Fatalf("note mapping ignored original comment: %+v", items)
	}
	bound, _, err := readRow[noteBinding](b.db, row.identityNamespace("note"), providerKey("", remote))
	checkBackend(t, err)
	if bound.Local != items.Operations[0].Comment || bound.LocalTask != link.Local {
		t.Fatalf("comment owner lost: %+v", bound)
	}
}

func TestTodoistDeltaChildAndCommentBeforeOwner(t *testing.T) {
	b, row, raw := backendFixture(t)
	incremental := false
	child := fixtureRemote("incoming-child", row.RemoteProject, "later-parent", false)
	note := jsontext.Value(`{"id":"later-note","item_id":"later-parent","posted_uid":"remote-author","content":"scoped report","is_deleted":false}`)
	outside := jsontext.Value(`{"id":"other-note","item_id":"other-task","posted_uid":"other-author","content":"private out-of-scope text","is_deleted":false}`)
	tombstone := jsontext.Value(`{"id":"unknown-deleted","is_deleted":true}`)
	drain := func(change delta) {
		t.Helper()
		checkBackend(t, b.stageChanges(row, raw, change))
		for i := 0; i < 10; i++ {
			var err error
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			if row.Pending == "" {
				return
			}
			checkBackend(t, b.applyPending(row, raw))
		}
		t.Fatal("cursor did not drain")
	}
	drain(delta{Token: "first-token", Full: &incremental, Tasks: []jsontext.Value{child, tombstone}, Notes: []jsontext.Value{note, outside, tombstone}})
	local, err := b.local.ListTasks(row.Project, tracking.PageRequest{})
	checkBackend(t, err)
	outsideStored, err := b.db.Scan(row.deferredNamespace("other-task"), "", 1)
	checkBackend(t, err)
	if row.Token != "first-token" || len(local.Items) != 0 || len(outsideStored) != 1 ||
		strings.Contains(string(outsideStored[0].Value), "private out-of-scope text") {
		t.Fatalf("pending delta guessed scope or stalled: %+v %+v", row, local)
	}
	issues, _, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	if len(issues) != 1 || !strings.Contains(issues[0].Reason, "native parent") {
		t.Fatalf("unrelated notes or tombstones created a project issue: %+v", issues)
	}
	drain(delta{Token: "next-token", Full: &incremental, Tasks: []jsontext.Value{fixtureRemote("later-parent", row.RemoteProject, "", false)}})
	parent, _, err := b.taskByRemote(row, "later-parent")
	checkBackend(t, err)
	if parent.Local == "" {
		t.Fatal("owner was not ingested independently")
	}
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("task_id") != "later-parent" {
			t.Error("read guessed comment scope", r.URL.String())
		}
		if r.URL.Query().Get("cursor") == "" {
			_, _ = io.WriteString(w, `{"results":[],"next_cursor":"literal-page-2"}`)
			return
		}
		if r.URL.Query().Get("cursor") != "literal-page-2" {
			t.Error("opaque page token changed")
		}
		_, _ = io.WriteString(w, `{"results":[{"id":"later-note","posted_uid":"remote-author","content":"scoped report","is_deleted":false}],"next_cursor":null}`)
	})
	for range 2 {
		ok, err := b.reconcileDeferred(t.Context(), client, row, raw, parent)
		checkBackend(t, err)
		if !ok {
			t.Fatal("known owner didn't reactivate deferred row")
		}
	}
	comment, err := b.local.ListComments(row.Project, parent.Local, tracking.PageRequest{})
	checkBackend(t, err)
	boundChild, _, err := b.taskByRemote(row, "incoming-child")
	checkBackend(t, err)
	relationship, err := b.local.GetTaskRelationships(row.Project, boundChild.Local)
	checkBackend(t, err)
	if row.Token != "next-token" || relationship.ParentID != parent.Local || len(comment.Items) != 1 ||
		comment.Items[0].Body != "scoped report" || comment.Items[0].Provenance.Author != "remote-author" {
		t.Fatalf("deferred ownership failed: %+v %+v %+v", row, relationship, comment)
	}
	issues, _, err = b.Issues(row.Project, "")
	checkBackend(t, err)
	if len(issues) != 1 || issues[0].Decision != "reconciled" {
		t.Fatalf("deferred issue did not retain closure evidence: %+v", issues)
	}
}

func TestTodoistDeltaSortsNativeParentsWithinBatch(t *testing.T) {
	b, row, raw := backendFixture(t)
	full := false
	child := fixtureRemote("a-child", row.RemoteProject, "z-parent", false)
	parent := fixtureRemote("z-parent", row.RemoteProject, "", false)
	checkBackend(t, b.stageChanges(row, raw, delta{Token: "ordered-token", Full: &full, Tasks: []jsontext.Value{child, parent}}))
	for range 2 {
		var err error
		row, raw, err = b.readConnection(row.Project)
		checkBackend(t, err)
		checkBackend(t, b.applyPending(row, raw))
	}
	storedParent, _, err := b.taskByRemote(row, "z-parent")
	checkBackend(t, err)
	storedChild, _, err := b.taskByRemote(row, "a-child")
	checkBackend(t, err)
	graph, err := b.local.GetTaskRelationships(row.Project, storedChild.Local)
	checkBackend(t, err)
	if graph.ParentID != storedParent.Local {
		t.Fatalf("no parent-first ordering: %+v", graph)
	}
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	cycle := []jsontext.Value{child, fixtureRemote("z-parent", row.RemoteProject, "a-child", false)}
	if err := b.stageChanges(row, raw, delta{Token: "invalid-cycle-token", Full: &full, Tasks: cycle}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("cyclic provider graph accepted: %v", err)
	}
}

func commitTaskDelta(t *testing.T, b *Backend, owner project.ID, tasks ...jsontext.Value) {
	t.Helper()
	row, raw, err := b.readConnection(owner)
	checkBackend(t, err)
	checkBackend(t, b.stageChanges(row, raw, delta{Token: "test-delta", Tasks: tasks}))
	for {
		row, raw, err = b.readConnection(owner)
		checkBackend(t, err)
		if row.Pending == "" {
			return
		}
		checkBackend(t, b.applyPending(row, raw))
	}
}

func TestTodoistDeferredChildFollowsCurrentScopedObservation(t *testing.T) {
	for _, scenario := range []string{"deleted and restored", "new parent", "malformed", "outside project"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, _ := backendFixture(t)
			child := fixtureRemote("child", row.RemoteProject, "old-parent", false)
			commitTaskDelta(t, b, row.Project, child)
			commitTaskDelta(t, b, row.Project, child)
			newChild := changeFixtureTask(t, child, "parent_id", "new-parent")
			switch scenario {
			case "deleted and restored":
				commitTaskDelta(t, b, row.Project, jsontext.Value(`{"id":"child","is_deleted":true}`))
				commitTaskDelta(t, b, row.Project, newChild)
			case "new parent":
				commitTaskDelta(t, b, row.Project, newChild)
			case "malformed":
				commitTaskDelta(t, b, row.Project, jsontext.Value(`{"id":"child","is_deleted":false,"project_id":"remote-project"}`))
			case "outside project":
				foreign := changeFixtureTask(t, child, "project_id", "unrelated")
				commitTaskDelta(t, b, row.Project, foreign)
				issues, _, err := b.Issues(row.Project, "")
				checkBackend(t, err)
				if !slices.ContainsFunc(issues, func(i Issue) bool { return i.Reason == "deferred task moved outside the bound project" }) {
					t.Fatalf("missing scoped move notice: %+v", issues)
				}
			}
			oldOwner := importFixtureTask(t, b, row, fixtureRemote("old-parent", row.RemoteProject, "", false))
			row, raw, err := b.readConnection(row.Project)
			checkBackend(t, err)
			if handled, err := b.reconcileDeferred(t.Context(), nil, row, raw, oldOwner); handled || err != nil {
				t.Fatalf("stale snapshot survived reconciliation: handled=%t err=%v", handled, err)
			}
			link, _, err := b.taskByRemote(row, "child")
			checkBackend(t, err)
			if link.Local != "" {
				t.Fatalf("stale child got a binding: %+v", link)
			}
			newOwner := importFixtureTask(t, b, row, fixtureRemote("new-parent", row.RemoteProject, "", false))
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			handled, err := b.reconcileDeferred(t.Context(), nil, row, raw, newOwner)
			checkBackend(t, err)
			if handled != (scenario == "deleted and restored" || scenario == "new parent") {
				t.Fatalf("unexpected treatment of latest snapshot: handled=%t", handled)
			}
			if handled {
				link, _, err = b.taskByRemote(row, "child")
				checkBackend(t, err)
				graph, err := b.local.GetTaskRelationships(row.Project, link.Local)
				checkBackend(t, err)
				if graph.ParentID != newOwner.Local {
					t.Fatalf("wrong parent retained: %+v", graph)
				}
			}
		})
	}
}

func TestTodoistContentAdoptionKeepsIndependentFieldsAndWorkflowIssues(t *testing.T) {
	b, row, _ := backendFixture(t)
	wire := fixtureRemote("task-with-edits", row.RemoteProject, "", false)
	link := importFixtureTask(t, b, row, wire)
	task, err := b.local.GetTask(row.Project, link.Local)
	checkBackend(t, err)
	_, err = b.local.UpdateTask(row.Project, task.ID, task.Revision, tracking.TaskDraft{
		Title: "Local title", Description: "Local description", Priority: 2, Labels: []string{"local"},
	})
	checkBackend(t, err)
	remote := changeFixtureTask(t, wire, "content", "Remote title")
	remote = changeFixtureTask(t, remote, "labels", []string{"remote"})
	moved := changeFixtureTask(t, remote, "section_id", "ship")
	commitTaskDelta(t, b, row.Project, moved)
	issues, _, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	var workflow, content Issue
	for _, issue := range issues {
		switch issue.Reason {
		case conflictContent:
			content = issue
		case conflictWorkflow:
			workflow = issue
		}
	}
	if content.Content == nil || content.Content.Title != "Remote title" || !slices.Equal(content.Content.Labels, []string{"remote"}) ||
		workflow.Placement == nil || workflow.Placement.Section != "ship" {
		t.Fatalf("missing scoped conflict evidence: %+v", issues)
	}
	commitTaskDelta(t, b, row.Project, remote)
	if err := b.Resolve(row.Project, workflow.ID, workflow.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("reconciled workflow observation accepted a stale resolution: %v", err)
	}
	blocked, err := b.taskBlocked(row, task.ID, false)
	checkBackend(t, err)
	if !blocked {
		t.Fatal("workflow correction removed the independent content block")
	}
	issues, _, err = b.Issues(row.Project, "")
	checkBackend(t, err)
	for _, issue := range issues {
		if issue.ID == content.ID {
			content = issue
		}
	}
	checkBackend(t, b.Resolve(row.Project, content.ID, content.Version, "adopt-content"))
	after, err := b.local.GetTask(row.Project, task.ID)
	checkBackend(t, err)
	if after.Title != "Remote title" || after.Description != "Local description" || after.Priority != 2 ||
		!slices.Equal(after.Labels, []string{"remote"}) || after.OriginalReport != task.OriginalReport ||
		after.DecisionVersion != task.DecisionVersion || after.Phase != tracking.PhaseBacklog || after.Delivery.State != "" {
		t.Fatalf("conflict adoption rewrote independent fields or workflow: %+v", after)
	}
	commitTaskDelta(t, b, row.Project, moved)
	issues, _, err = b.Issues(row.Project, "")
	checkBackend(t, err)
	if !slices.ContainsFunc(issues, func(i Issue) bool { return i.ID == workflow.ID && i.Decision == "" && i.Version > workflow.Version }) {
		t.Fatalf("a repeated provider move did not reopen its conflict: %+v", issues)
	}
}

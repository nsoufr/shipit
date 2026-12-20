package todoist

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTodoistCustomStatusCreateUpdateAndReplay(t *testing.T) {
	b, row, raw := backendFixture(t)
	view := tracking.FlowView{ProjectID: row.Project, Name: "review", Source: "user", Definition: flow.Default()}
	view.Definition.Phases[3].Statuses = []string{"queued", "em_revisao", "em-revisao"}
	task, err := b.local.CreateFlowTask(view, tracking.NewTask{
		Title: "Fixture report", OriginalReport: "Original report", Labels: []string{"keep"},
		Priority: tracking.P1, Phase: tracking.PhaseQA,
	})
	checkBackend(t, err)
	move := func(status tracking.Status) {
		t.Helper()
		receipt, err := b.local.UpdateCard(view, task.ID, task.Revision,
			tracking.CardUpdate{Phase: tracking.PhaseQA, Status: status, Actor: "fixture"}, false)
		checkBackend(t, err)
		task = receipt.Task
	}
	move("em_revisao")

	wire := changeFixtureTask(t, fixtureRemote("outbound", row.RemoteProject, "", false), "section_id", "qa")
	var mu sync.Mutex
	var sent []string
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/tasks/outbound":
			_, _ = w.Write(wire)
		case "/api/v1/sync":
			var commands []struct {
				ID   string `json:"uuid"`
				Type string `json:"type"`
				Temp string `json:"temp_id"`
				Args struct {
					Labels []string `json:"labels"`
				} `json:"args"`
			}
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			if err := json.Unmarshal([]byte(r.Form.Get("commands")), &commands); err != nil || len(commands) != 1 {
				t.Errorf("unexpected synthetic commands %s: %v", r.Form.Get("commands"), err)
				return
			}
			cmd := commands[0]
			sent = append(sent, cmd.Type)
			fields := map[string]any{"sync_status": map[string]string{cmd.ID: "ok"}}
			if cmd.Type == "item_add" {
				fields["temp_id_mapping"] = map[string]string{cmd.Temp: "outbound"}
			}
			var item map[string]any
			if err := json.Unmarshal(wire, &item); err != nil {
				t.Error(err)
				return
			}
			item["labels"] = cmd.Args.Labels
			wire, _ = json.Marshal(item)
			body, _ := json.Marshal(fields)
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	})
	export := func(want bool) {
		t.Helper()
		row, raw, err = b.readConnection(row.Project)
		checkBackend(t, err)
		current, graph, checks, err := b.local.TodoistTaskSource(row.Project, task.ID)
		checkBackend(t, err)
		binding, _, err := b.taskByLocal(row, task.ID)
		checkBackend(t, err)
		planned, err := b.exportTask(t.Context(), client, row, raw, current, graph, binding, checks)
		checkBackend(t, err)
		if planned != want {
			t.Fatalf("planned = %t, want %t", planned, want)
		}
		if planned {
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
		}
	}
	observe := func(label string) {
		t.Helper()
		item, err := client.GetTask(t.Context(), "outbound")
		checkBackend(t, err)
		if !slices.Equal(item.Labels, []string{"keep", label}) {
			t.Fatalf("provider labels = %v", item.Labels)
		}
		mu.Lock()
		copyWire := slices.Clone(wire)
		mu.Unlock()
		id, err := identity(jsontext.Value(copyWire))
		checkBackend(t, err)
		write, err := b.observeTask(row, id, jsontext.Value(copyWire))
		checkBackend(t, err)
		checkBackend(t, b.commit(row, "custom-status-observed", write))
		got, err := b.local.GetTask(row.Project, task.ID)
		checkBackend(t, err)
		if got.Status != task.Status || got.Revision != task.Revision || got.Phase != tracking.PhaseQA {
			t.Fatalf("provider confirmation changed canonical placement: %+v", got)
		}
	}
	export(true)
	observe("shipit-status-v2-em_revisao")
	export(false)
	move("em-revisao")
	export(true)
	observe("shipit-status-v2-em-revisao")
	export(false)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(sent, []string{"item_add", "item_update"}) {
		t.Fatalf("provider commands = %v", sent)
	}
}

func TestTodoistRejectsUnencodableLocalStatus(t *testing.T) {
	b, row, raw := backendFixture(t)
	task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Damaged placement"})
	checkBackend(t, err)
	current, graph, checks, err := b.local.TodoistTaskSource(row.Project, task.ID)
	checkBackend(t, err)
	current.Status = "invalid status"
	handled, err := b.exportTask(t.Context(), nil, row, raw, current, graph, taskBinding{}, checks)
	checkBackend(t, err)
	after, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if !handled || after.Active != "" {
		t.Fatalf("invalid local status yielded a provider action: %+v", after)
	}
}

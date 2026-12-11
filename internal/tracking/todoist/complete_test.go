package todoist

import (
	jsonv1 "encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

// A complete card projects to its phase and the managed status label.
// The provider item stays open and the card retains independent delivery evidence.
func TestTodoistProjectsCompletedCardWithoutClosingRemoteItem(t *testing.T) {
	b, row, raw := backendFixture(t)
	wire := fixtureRemote("outbound", row.RemoteProject, "", false)
	binding := importFixtureTask(t, b, row, wire)
	task, err := b.local.GetTask(row.Project, binding.Local)
	checkBackend(t, err)
	moved := moveFixtureCard(t, b, task, tracking.PhaseShip, tracking.StatusComplete)
	task = moved.Task
	if task.Phase != tracking.PhaseShip || task.Status != tracking.StatusComplete ||
		moved.Audit.Kind != tracking.CardMoved || moved.Audit.PreviousPhase != tracking.PhaseBacklog ||
		task.Delivery.State != "" {
		t.Fatalf("completion recorded %+v", moved)
	}
	var mu sync.Mutex
	var types []string
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tasks/outbound":
			_, _ = w.Write(wire)
		case "/api/v1/tasks":
			checkBackend(t, jsonv1.NewEncoder(w).Encode(map[string]any{"results": []jsonv1.RawMessage{jsonv1.RawMessage(wire)}, "next_cursor": nil}))
		case "/api/v1/sync":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			var commands []struct {
				UUID string         `json:"uuid"`
				Type string         `json:"type"`
				Args map[string]any `json:"args"`
			}
			if err := jsonv1.Unmarshal([]byte(r.Form.Get("commands")), &commands); err != nil {
				t.Error(err)
				return
			}
			status := map[string]string{}
			mu.Lock()
			for _, c := range commands {
				types = append(types, c.Type)
				switch c.Type {
				case "item_move":
					if c.Args["section_id"] != "ship" {
						t.Errorf("moved to %v", c.Args)
					}
				case "item_update":
					labels, _ := c.Args["labels"].([]any)
					if !slices.Contains(labels, any(statusLabels[tracking.StatusComplete])) {
						t.Errorf("labels %v", c.Args)
					}
				default:
					t.Errorf("unexpected command %s", c.Type)
				}
				status[c.UUID] = "ok"
			}
			mu.Unlock()
			encoded, _ := jsonv1.Marshal(status)
			_, _ = fmt.Fprintf(w, `{"sync_status":%s}`, encoded)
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
	checkBackend(t, b.dispatchOperation(t.Context(), client, after, raw))
	latest, _, err := b.taskByLocal(after, task.ID)
	checkBackend(t, err)
	if latest.Position.Section != "ship" || latest.Position.Status != tracking.StatusComplete || latest.Position.Completed {
		t.Fatalf("completed task projected as %+v", latest.Position)
	}
	if !slices.Equal(types, []string{"item_move", "item_update"}) {
		t.Fatalf("commands %v", types)
	}
}

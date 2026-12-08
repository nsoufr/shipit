package todoist

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestTodoistAdapterSmoke(t *testing.T) {
	const project = "opaque-project"
	var mu sync.Mutex
	labels := []string{"keep-user-label", "shipit-status-v1-queued"}
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fixtureToken {
			t.Error("request lacked provider authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/sections":
			fmt.Fprint(w, `{"results":[{"id":"opaque-build","project_id":"opaque-project","name":"Build","is_archived":false,"is_deleted":false}],"next_cursor":null}`)
		case "/api/v1/tasks":
			wire, err := json.Marshal(labels)
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, `{"results":[{"id":"parent","project_id":"opaque-project","parent_id":null,"section_id":"opaque-build","priority":1,"content":"Parent","description":"","checked":false,"is_deleted":false,"labels":[]},{"id":"child","project_id":"opaque-project","parent_id":"parent","section_id":null,"priority":4,"content":"Child","description":"Original + 🚀","checked":false,"is_deleted":false,"labels":%s}],"next_cursor":null}`, wire)
		case "/api/v1/comments":
			if r.URL.Query().Get("task_id") != "child" {
				t.Error("comment lookup lost original task scope")
			}
			fmt.Fprint(w, `{"results":[{"id":"opaque-note","posted_uid":"000099","content":"Original comment","posted_at":null}],"next_cursor":null}`)
		case "/api/v1/sync":
			if r.Method != http.MethodPost {
				t.Error("expected a POST mutation")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var commands []struct {
				UUID string
				Type string
				Args map[string]json.RawMessage
			}
			if err := json.Unmarshal([]byte(r.PostForm.Get("commands")), &commands); err != nil ||
				len(commands) != 1 || commands[0].Type != "item_update" ||
				string(commands[0].Args["id"]) != `"child"` || len(commands[0].Args) != 2 {
				t.Errorf("expected a status-only update: %+v %v", commands, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := json.Unmarshal(commands[0].Args["labels"], &labels); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"sync_status":{%q:"ok"}}`, commands[0].UUID)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()
	sections, err := client.ListSections(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := BindSections(project, map[tracking.Phase]ResourceID{tracking.PhaseBuild: "opaque-build"}, sections)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := client.ListTasks(ctx, project)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("task read: %v, %v", tasks, err)
	}
	desired := Position{Phase: tracking.PhaseBuild, Status: tracking.StatusBlocked}
	patch, err := binding.Project(tasks[1], &tasks[0], desired)
	if err != nil || patch.SectionID != "" || !slices.Equal(patch.Labels, []string{"keep-user-label", "shipit-status-v1-blocked"}) {
		t.Fatalf("workflow patch: %+v, %v", patch, err)
	}
	update, err := UpdateTask(op1, Existing(tasks[1].ID), TaskFields{Labels: &patch.Labels})
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := client.Execute(ctx, update)
	if err != nil || len(receipts) != 1 || receipts[0].Outcome != Succeeded {
		t.Fatalf("status update: %+v, %v", receipts, err)
	}
	tasks, err = client.ListTasks(ctx, project)
	if err != nil || len(tasks) != 2 || tasks[1].ParentID != "parent" ||
		tasks[1].Description != "Original + 🚀" || !slices.Equal(tasks[1].Labels, patch.Labels) {
		t.Fatalf("post-update tasks: %+v %v", tasks, err)
	}
	position, err := binding.Observe(tasks[1], &tasks[0])
	if err != nil || position != desired {
		t.Fatalf("post-update position: %+v %v", position, err)
	}
	comments, err := client.ListComments(ctx, CommentScope{TaskID: tasks[1].ID})
	if err != nil || len(comments) != 1 || comments[0].Content == nil || *comments[0].Content != "Original comment" ||
		comments[0].PostedAt != nil || comments[0].PostedBy != "000099" {
		t.Fatalf("comments changed: %+v %v", comments, err)
	}
	t.Log("synthetic Todoist readback preserved hierarchy and user labels after Sync projection")
}

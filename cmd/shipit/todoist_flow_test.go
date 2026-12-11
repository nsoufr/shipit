package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTodoistFlowSectionsCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	sessionOK(t, os.MkdirAll(f.config, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "todoist-fixture.token"), []byte("synthetic-flow-token"), 0600))
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := successJSON[tracking.Project](t, f, "project", "create", "--repo", repo, "--name", "Synthetic flow").ID
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), []byte(`{"version":1,"flows":{"custom":{"phases":[{"name":"triage"},{"name":"follow-up"}],"done":"follow-up"}},"projects":{"`+string(owner)+`":{"flow":"custom"}}}`), 0600))
	project := map[string]any{"id": "board", "name": "Fixture", "is_archived": false, "is_deleted": false}
	section := func(id, name string) map[string]any {
		return map[string]any{"id": id, "name": name, "project_id": "board", "is_archived": false, "is_deleted": false}
	}
	item := func(id, title, placement string) map[string]any {
		return map[string]any{"id": id, "project_id": "board", "section_id": placement, "parent_id": nil, "content": title,
			"description": "original report", "priority": 4, "labels": []string{"shipit-status-v1-queued"}, "checked": false, "is_deleted": false}
	}
	sections := []any{section("opaque-triage", "triage"), section("opaque-legacy", "Ready to delegate")}
	incoming := item("remote-intake", "Incoming", "opaque-triage")
	held := item("remote-held", "Legacy", "opaque-legacy")
	items := []any{incoming, held}
	var mu sync.Mutex
	var created []string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reply := func(body any) { _ = json.NewEncoder(w).Encode(body) }
		if r.Header.Get("Authorization") != "Bearer synthetic-flow-token" {
			t.Error("fixture did not receive its credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/projects/board":
			reply(project)
		case "/api/v1/sections":
			reply(map[string]any{"results": sections, "next_cursor": nil})
		case "/api/v1/tasks":
			reply(map[string]any{"results": items, "next_cursor": nil})
		case "/api/v1/tasks/remote-intake":
			reply(incoming)
		case "/api/v1/sync":
			if r.FormValue("resource_types") == `["user"]` {
				reply(map[string]any{"user": map[string]any{"id": "fixture-account"}})
				return
			}
			if commands := r.FormValue("commands"); commands != "" {
				var batch []struct {
					Kind string            `json:"type"`
					UUID string            `json:"uuid"`
					Temp string            `json:"temp_id"`
					Args map[string]string `json:"args"`
				}
				if err := json.Unmarshal([]byte(commands), &batch); err != nil || len(batch) != 1 ||
					(batch[0].Kind != "section_add" || batch[0].Args["name"] != "follow-up" || batch[0].Args["project_id"] != "board") &&
						(batch[0].Kind != "item_move" || batch[0].Args["id"] != "remote-intake" || batch[0].Args["section_id"] != "opaque-follow-up") {
					t.Errorf("unexpected synthetic command: %s", commands)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				cmd := batch[0]
				if cmd.Kind == "item_move" {
					incoming["section_id"] = cmd.Args["section_id"]
					reply(map[string]any{"sync_status": map[string]string{cmd.UUID: "ok"}})
					return
				}
				created = append(created, cmd.Args["name"])
				sections = append(sections, section("opaque-follow-up", cmd.Args["name"]))
				reply(map[string]any{"sync_status": map[string]string{cmd.UUID: "ok"}, "temp_id_mapping": map[string]string{cmd.Temp: "opaque-follow-up"}})
				return
			}
			reply(map[string]any{"full_sync": r.FormValue("sync_token") == "*", "sync_token": "fixture-token",
				"projects": []any{project}, "sections": sections, "items": items, "notes": []any{}})
		default:
			t.Errorf("unexpected synthetic request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	bind := f.call(t, "--json", "project", "todoist", "bind", "--project-id", string(owner), "--remote-project", "board", "--origin", provider.URL)
	if bind.code != 0 {
		t.Fatalf("bind using the flow without section flags: %+v", bind)
	}
	client := daemon.Client{RuntimeDir: f.run}
	eventuallyTodoist(t, func() bool {
		status, err := client.TodoistStatus(t.Context(), owner)
		return err == nil && status.Setup == "confirmed" && status.Problem == "reconciliation-conflict"
	})
	tasks := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", string(owner))
	if len(tasks.Items) != 2 {
		t.Fatalf("lost provider tasks: %+v", tasks)
	}
	var intake tracking.Task
	for _, task := range tasks.Items {
		if task.Title == "Incoming" {
			intake = task
		}
		if task.Phase != "triage" || task.OriginalReport != "original report" {
			t.Fatalf("imported task did not use flow intake or preserve original: %+v", task)
		}
	}
	issues, err := client.TodoistIssues(t.Context(), owner, "")
	sessionOK(t, err)
	if len(issues.Issues) != 1 || issues.Issues[0].Remote != "remote-held" {
		t.Fatalf("placement hold did not preserve provider identity: %+v", issues)
	}
	successJSON[tracking.CardReceipt](t, f, "task", "move", "--project-id", string(owner), "--task-id", string(intake.ID),
		"--revision", strconv.FormatUint(intake.Revision, 10), "--actor", "fixture", "--phase", "follow-up", "--status", "queued")
	_, err = client.SyncTodoist(t.Context(), owner, false)
	sessionOK(t, err)
	eventuallyTodoist(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return incoming["section_id"] == "opaque-follow-up"
	})
	operations, err := client.TodoistOperations(t.Context(), owner, "")
	sessionOK(t, err)
	human := f.call(t, "project", "todoist", "operations", "--project-id", string(owner))
	if human.code != 0 || !strings.Contains(human.out, "Section for phase follow-up") || len(operations.Operations) != 2 {
		t.Fatalf("section journal missing from operation history: %+v %+v", human, operations)
	}
	mu.Lock()
	defer mu.Unlock()
	if held["section_id"] != "opaque-legacy" {
		t.Fatalf("unresolved legacy placement was changed: %+v", held)
	}
	if !slices.Equal(created, []string{"follow-up"}) || len(sections) != 3 {
		t.Fatalf("missing section was not created exactly once with legacy sections retained: %v %v", created, sections)
	}
}

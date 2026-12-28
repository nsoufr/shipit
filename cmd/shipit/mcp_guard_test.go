package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

// shipit mcp applies the backend guard of the shipit commands before each
// tool's daemon request, in both scopes: a project configured for Todoist
// without an effective binding is refused with the command's own code and
// wording, and a local project costs no request more than the command.
func TestMCPAppliesTheBackendGuardOfTheCommandsCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("e", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Project")
	card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Card")
	body := filepath.Join(f.root, "artifact body")
	sessionOK(t, os.WriteFile(body, []byte("The plan.\n"), 0600))
	plan := successJSON[tracking.ArtifactVersion](t, f, "task", "artifact", "create", "--project-id", owner, "--task-id", string(card.ID), "--title", "Plan", "--input", body)
	get := []string{"--json", "task", "get", "--project-id", owner, "--task-id", string(card.ID)}
	proxy, record := f.recorded(t, "recording", nil)

	// A local project: the tool asks what the command asks, and no more.
	if got := proxy.call(t, get...); got.code != 0 || !slices.Equal(record.take(), []string{"task.get"}) {
		t.Fatalf("task get of a local project = %+v", got)
	}
	session := startMCP(t, proxy.command(t, mcpArgs("session", owner, card.ID, "fixture")...))
	if read := mcpOK[tracking.Task](session, "task_get", map[string]any{}); read.ID != card.ID || !slices.Equal(record.take(), []string{"task.get"}) {
		t.Fatalf("task_get of a local project = %+v", read)
	}
	reported := mcpOK[tracking.CardReceipt](session, "task_report", map[string]any{"revision": 1, "status": "running", "summary": "Local."})
	if reported.Task.Revision != 2 || !slices.Equal(record.take(), []string{"task.report"}) {
		t.Fatalf("task_report of a local project = %+v", reported)
	}

	// The same project configured for Todoist, with no binding. The command
	// is refused, and so is every tool of the server that was already
	// running and of one started now, in either scope.
	sessionOK(t, os.MkdirAll(f.config, 0700))
	writeConfig(t, f.config, `{"version":1,"backend":"todoist"}`)
	refused := proxy.call(t, get...)
	jsonError(t, refused, 1, "unsupported_backend")
	if requests := record.take(); !slices.Equal(requests, []string{"todoist.status"}) {
		t.Fatalf("the refused command asked %q", requests)
	}
	var wording struct {
		Error struct{ Message string } `json:"error"`
	}
	sessionOK(t, json.Unmarshal([]byte(refused.errOut), &wording))
	calls := map[string]map[string]any{
		"task_get":          {},
		"task_report":       {"revision": 2, "status": "running", "summary": "Refused."},
		"task_move":         {"revision": 2, "phase": "build", "status": "queued"},
		"task_link_pr":      {"revision": 2, "pr_url": "https://github.com/example/widgets/pull/1"},
		"task_create":       {"title": "Refused"},
		"inbox_create":      {"kind": "notification", "message": "Refused."},
		"artifact_list":     {},
		"artifact_versions": {"artifact_id": plan.ID},
		"artifact_read":     {"artifact_id": plan.ID, "version": 1},
		"decision_list":     {},
		"comment_list":      {},
	}
	run := proxy.command(t, mcpArgs("run", owner, card.ID, "fixture")...)
	run.Env = append(run.Env, daemon.FlowLeaseEnv+"=not-a-credential-the-daemon-issued")
	for scope, server := range map[string]*mcpPeer{
		"session that was running": session,
		"session":                  startMCP(t, proxy.command(t, mcpArgs("session", owner, card.ID, "fixture")...)),
		"run":                      startMCP(t, run),
	} {
		for tool, arguments := range calls {
			record.take()
			failure := server.refused("unsupported_backend", tool, arguments)
			if requests := record.take(); failure.Message != wording.Error.Message || !strings.Contains(failure.Message, "Todoist tracking requires a verified binding") ||
				!strings.Contains(failure.Next, "until the user has verified the project's Todoist binding") || !slices.Equal(requests, []string{"todoist.status"}) {
				t.Errorf("%s, %s: %+v after the daemon requests %q", scope, tool, failure, requests)
			}
		}
		if scope != "session that was running" {
			if got := server.end(); got.code != 0 || got.errOut != "" {
				t.Fatalf("%s: end of input = %+v", scope, got)
			}
		}
	}
	client := daemon.Client{RuntimeDir: f.run}
	if kept, err := client.GetTask(t.Context(), reported.Task.ProjectID, card.ID); err != nil || kept.Revision != 2 || kept.PRURL != "" || kept.Phase != reported.Task.Phase {
		t.Fatalf("card after the refused calls = %+v, %v", kept, err)
	}

	// With an effective binding the command works and so does the tool,
	// after the same question. The daemon of this fixture has no binding:
	// a peer changes the one member of its answer that the guard reads.
	bound, asked := f.recorded(t, "bound", func(method string, reply []byte) []byte {
		var frame, status map[string]json.RawMessage
		if method != "todoist.status" || json.Unmarshal(reply, &frame) != nil || json.Unmarshal(frame["result"], &status) != nil ||
			string(status["effective_backend"]) != `""` {
			return reply
		}
		status["effective_backend"] = json.RawMessage(`"todoist"`)
		frame["result"], _ = json.Marshal(status)
		changed, _ := json.Marshal(frame)
		return append(changed, '\n')
	})
	if got := bound.call(t, get...); got.code != 0 || !slices.Equal(asked.take(), []string{"todoist.status", "task.get"}) {
		t.Fatalf("task get with an effective binding = %+v", got)
	}
	server := startMCP(t, bound.command(t, mcpArgs("session", owner, card.ID, "fixture")...))
	if read := mcpOK[tracking.Task](server, "task_get", map[string]any{}); read.ID != card.ID || !slices.Equal(asked.take(), []string{"todoist.status", "task.get"}) {
		t.Fatalf("task_get with an effective binding = %+v", read)
	}
	moved := mcpOK[tracking.CardReceipt](server, "task_move", map[string]any{"revision": 2, "phase": "build", "status": "queued"})
	if moved.Task.Revision != 3 || !slices.Equal(asked.take(), []string{"todoist.status", "task.move"}) {
		t.Fatalf("task_move with an effective binding = %+v", moved)
	}

	if got := server.end(); got.code != 0 || got.errOut != "" {
		t.Fatalf("end of input = %+v", got)
	}

	// A configuration that cannot be read is the command's error too, and
	// nothing is asked of the daemon. It is the configuration of another
	// directory: the daemon reads its own every second.
	unreadable := filepath.Join(f.root, "unreadable configuration")
	sessionOK(t, os.Mkdir(unreadable, 0700))
	writeConfig(t, unreadable, `{"version":1,`)
	jsonError(t, bound.call(t, append([]string{"--config-dir", unreadable}, get...)...), 1, "configuration_error")
	server = startMCP(t, bound.command(t, append([]string{"--config-dir", unreadable}, mcpArgs("session", owner, card.ID, "fixture")...)...))
	failure := server.refused("configuration_error", "task_get", map[string]any{})
	if requests := asked.take(); len(requests) != 0 || !strings.Contains(failure.Message, "config.json") || !strings.Contains(failure.Next, "until the user has corrected") {
		t.Fatalf("unreadable configuration: %+v after the daemon requests %q", failure, requests)
	}
	if got := server.end(); got.code != 0 || got.errOut != "" {
		t.Fatalf("end of input = %+v", got)
	}
}

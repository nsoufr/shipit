package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/tracking/todoist"
)

func TestTodoistReconciliationCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	sessionOK(t, os.MkdirAll(f.config, 0700))
	const credential = "synthetic-fixture-token"
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "todoist-fixture.token"), []byte(credential), 0600))
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+credential {
			t.Error("credential was not read by the daemon")
		}
		http.Error(w, "deliberately echoing "+credential, http.StatusUnauthorized)
	}))
	defer provider.Close()

	stop := f.startDaemon(t, "daemon")
	owner := successJSON[tracking.Project](t, f, "project", "create", "--repo", repo, "--name", "Synthetic Todoist").ID
	status := func() cliResult {
		t.Helper()
		return f.call(t, "--json", "project", "todoist", "status", "--project-id", string(owner))
	}
	before := status()
	bind := f.call(t, "--json", "project", "todoist", "bind", "--project-id", string(owner), "--remote-project", "test-project",
		"--origin", provider.URL, "--section", "backlog=test-backlog", "--section", "shaping=test-shaping", "--section", "build=test-build",
		"--section", "qa=test-qa", "--section", "ship=test-ship", "--section", "tad=test-tad")
	client := daemon.Client{RuntimeDir: f.run}
	eventuallyTodoist(t, func() bool {
		seen, err := client.TodoistStatus(t.Context(), owner)
		return err == nil && seen.Problem == "authentication"
	})
	if requests.Load() == 0 {
		t.Fatalf("Todoist binding never validated with the provider: status=%+v binding=%+v", before, bind)
	}
	stop(syscall.SIGTERM)
	stop = f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	after := status()
	if before.code != 0 || after.code != 0 || !strings.Contains(after.out, "authentication") ||
		strings.Contains(after.out, "confirmed") || !strings.Contains(after.out, "failed") {
		t.Fatalf("unauthenticated setup must stay failed across daemon restart: before=%+v binding=%+v after=%+v", before, bind, after)
	}
	for _, result := range []cliResult{before, bind, after} {
		if strings.Contains(result.out+result.errOut, credential) {
			t.Fatal("provider response leaked a fixture credential")
		}
	}
}

func TestTodoistReconciliationCLIRecovery(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	sessionOK(t, os.MkdirAll(f.config, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "todoist-fixture.token"), []byte("synthetic-recovery-token"), 0600))
	p := newTodoistFixture(t)
	t.Cleanup(p.server.Close)
	client := daemon.Client{RuntimeDir: f.run}

	stopDaemon := launchTodoistDaemon(t, f)
	owner := successJSON[tracking.Project](t, f, "project", "create", "--repo", repo, "--name", "Remote fixture").ID
	local := successJSON[tracking.Task](t, f, "task", "create", "--project-id", string(owner), "--title", "Pending publication", "--original-report", "local report")

	todoistCall := func(action string, flags ...string) []string {
		return append([]string{"project", "todoist", action, "--project-id", string(owner)}, flags...)
	}
	bind := successJSON[todoist.SyncStatus](t, f, todoistCall("bind", "--remote-project", "test-project", "--origin", p.server.URL,
		"--section", "backlog=test-backlog", "--section", "shaping=test-shaping", "--section", "build=test-build",
		"--section", "qa=test-qa", "--section", "ship=test-ship", "--section", "tad=test-tad")...)
	if bind.Generation == "" || bind.Setup != "pending" {
		t.Fatalf("binding must start pending: %+v", bind)
	}
	var prepared []todoist.OperationStatus
	eventuallyTodoist(t, func() bool {
		page, err := client.TodoistOperations(t.Context(), owner, "")
		prepared = page.Operations
		return err == nil && len(prepared) == 1 && prepared[0].State == "pending" && prepared[0].Attempts == 0 && prepared[0].FirstAttempt.IsZero()
	})
	select {
	case <-p.firstSend:
		t.Fatal("provider saw the prepared command before the pre-dispatch interruption")
	default:
	}

	stopDaemon(syscall.SIGKILL)
	stopDaemon = launchTodoistDaemon(t, f)

	select {
	case <-p.firstSend:
	case <-time.After(10 * time.Second):
		status := f.call(t, "--json", "project", "settings", "--project-id", string(owner)).out
		stopDaemon(syscall.SIGTERM)
		db, err := store.Open(filepath.Join(f.data, "shipit.db"))
		sessionOK(t, err)
		records, err := db.Scan("todoist.pending."+string(owner), "", 1)
		sessionOK(t, err)
		sessionOK(t, db.Close())
		for _, record := range records {
			t.Logf("pending fixture batch: %s", record.Value)
		}
		t.Fatalf("no provider mutation: %s", status)
	}
	operations := successJSON[todoist.OperationPage](t, f, todoistCall("operations")...).Operations
	if len(operations) != 1 || operations[0].Task != local.ID || operations[0].State != "uncertain" ||
		operations[0].ID != prepared[0].ID || operations[0].Commands[0].UUID != prepared[0].Commands[0].UUID ||
		operations[0].Attempts != 1 || operations[0].FirstAttempt.IsZero() || len(operations[0].Commands) != 1 {
		t.Fatalf("send preceded durable journal/attempt: %+v", operations)
	}
	op := operations[0]
	stopDaemon(syscall.SIGKILL)
	stopDaemon = launchTodoistDaemon(t, f)
	defer stopDaemon(syscall.SIGTERM)

	eventuallyTodoist(t, func() bool {
		page, err := client.TodoistOperations(t.Context(), owner, "")
		operations := page.Operations
		return err == nil && len(operations) == 1 && operations[0].ID == op.ID && operations[0].Attempts == 2 &&
			operations[0].State == "confirmed" && operations[0].FirstAttempt.Equal(op.FirstAttempt) && operations[0].Commands[0].ResourceID == "fixture-created"
	})
	p.mu.Lock()
	if p.creates != 1 || len(p.writes) != 2 || p.writes[0] != p.writes[1] {
		t.Errorf("ambiguous create replay changed intent or duplicated resource: creates=%d writes=%d", p.creates, len(p.writes))
	}
	p.mu.Unlock()
	settings := successJSON[todoist.SyncStatus](t, f, "project", "settings", "--project-id", string(owner))
	if settings.Account != "fixture-user" || settings.Effective != "todoist" || settings.Source != "project-binding" || settings.Settings == nil {
		t.Fatalf("effective binding was not exposed in project settings: %+v", settings)
	}
	execution := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "get", "--project-id", string(owner))
	if execution.State == tracking.ExecutionEnabled {
		t.Fatalf("binding activated execution: %+v", execution)
	}
	list := func() tracking.Page[tracking.Task] {
		return successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", string(owner))
	}
	rows := list().Items
	if len(rows) != 2 {
		t.Fatalf("provider/local identities were not kept distinct: %+v", rows)
	}
	var inbound tracking.Task
	for _, task := range rows {
		if task.ID != local.ID {
			inbound = task
		}
	}
	if inbound.Title != "Remote report" || inbound.OriginalReport != "remote original" ||
		inbound.Phase != tracking.PhaseBacklog || inbound.Status != tracking.StatusQueued || inbound.DecisionVersion != 0 ||
		inbound.Delivery.State != "" {
		t.Fatalf("remote intake granted workflow authority: %+v", inbound)
	}
	metricsTo := time.Now().UTC()
	metricsArgs := []string{"metrics", "--project-id", string(owner), "--from", metricsTo.Add(-time.Hour).Format(time.RFC3339Nano),
		"--to", metricsTo.Format(time.RFC3339Nano)}
	readMetrics := func() tracking.MetricsReport {
		t.Helper()
		value := successJSON[tracking.MetricsReport](t, f, metricsArgs...)
		if !value.CaughtUp || value.ImportedTasks != 1 || value.Phases[0].Throughput != 0 ||
			value.Phases[0].StatusSeconds[tracking.StatusQueued] <= 0 {
			t.Fatalf("metrics inferred remote workflow or hid local evidence: %+v", value.MetricsValues)
		}
		return value
	}
	verifiedMetrics := readMetrics()
	comments := func() tracking.Page[tracking.Comment] {
		return successJSON[tracking.Page[tracking.Comment]](t, f, "task", "comment", "list", "--project-id", string(owner), "--task-id", string(inbound.ID))
	}
	if got := comments().Items; len(got) != 1 || got[0].Body != "first note" || got[0].Provenance.Author != "other-user" ||
		got[0].Provenance.Reference != "todoist:comment:fixture-note" {
		t.Fatalf("comment provenance was lost: %+v", got)
	}

	p.mu.Lock()
	p.changed = true
	p.mu.Unlock()
	successJSON[todoist.SyncStatus](t, f, todoistCall("sync")...)
	var conflict todoist.Issue
	eventuallyTodoist(t, func() bool {
		page, err := client.TodoistIssues(t.Context(), owner, "")
		if err != nil {
			return false
		}
		for _, issue := range page.Issues {
			if issue.Task == inbound.ID && strings.Contains(issue.Reason, "workflow") {
				conflict = issue
				return true
			}
		}
		return false
	})
	current := successJSON[tracking.Task](t, f, "task", "get", "--project-id", string(owner), "--task-id", string(inbound.ID))
	if current.Description != "remote edit" || current.OriginalReport != "remote original" ||
		current.Phase != tracking.PhaseBacklog || current.Delivery.State != "" || conflict.Inbox == "" {
		t.Fatalf("remote changes corrupted local authority or original content: %+v, %+v", current, conflict)
	}
	eventuallyTodoist(t, func() bool {
		page, err := client.ListComments(t.Context(), owner, inbound.ID, tracking.PageRequest{})
		return err == nil && len(page.Items) == 2
	})
	jsonError(t, f.call(t, append([]string{"--json"}, todoistCall("resolve", "--issue", conflict.ID, "--version", "999", "--decision", "acknowledge")...)...), 6, "conflict")
	jsonArgs := append([]string{"--json"}, todoistCall("issues")...)
	jsonResult := f.call(t, jsonArgs...)
	var issues todoist.IssuePage
	if jsonResult.code != 0 || jsonResult.errOut != "" || json.Unmarshal([]byte(jsonResult.out), &issues) != nil || len(issues.Issues) != 1 {
		t.Fatalf("CLI did not show the conflict: %+v", jsonResult)
	}
	placement := issues.Issues[0].Placement
	if placement == nil || placement.Section != "test-ship" || !placement.Completed ||
		strings.Contains(jsonResult.out, "synthetic-recovery-token") || strings.Contains(jsonResult.out, "remote edit") {
		t.Fatalf("workflow issue did not show the scoped observation: %+v", jsonResult)
	}
	if got := f.call(t, todoistCall("operations")...); got.code != 0 || !strings.Contains(got.out, op.ID) || !strings.Contains(got.out, "confirmed") {
		t.Fatalf("human receipt missing: %+v", got)
	}
	if got := f.call(t, todoistCall("issues")...); got.code != 0 || !strings.Contains(got.out, conflict.ID) ||
		!strings.Contains(got.out, `section "test-ship"`) || !strings.Contains(got.out, "completed true") ||
		strings.Contains(got.out, "synthetic-recovery-token") || strings.Contains(got.out, "remote edit") {
		t.Fatalf("human conflict missing: %+v", got)
	}
	if got := f.call(t, todoistCall("status")...); got.code != 0 || !strings.Contains(got.out, "effective \"todoist\"") {
		t.Fatalf("human status missing: %+v", got)
	}
	jsonError(t, f.call(t, append([]string{"--json"}, todoistCall("map", "--generation", bind.Generation, "--operation", op.ID, "--remote-id", "fixture-created")...)...), 6, "conflict")
	configured := []byte(`{"version":1,"backend":"todoist"}`)
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), configured, 0600))
	rows = list().Items
	if len(rows) != 2 {
		t.Fatal("verified configured Todoist hid materialized workflow")
	}
	resumed := successJSON[todoist.SyncStatus](t, f, todoistCall("retry")...)
	if resumed.Effective != "todoist" {
		t.Fatalf("retry changed effective backend: %+v", resumed)
	}
	// Let the requested scan settle before unbinding its generation.
	eventuallyTodoist(t, func() bool {
		settled, err := client.TodoistStatus(t.Context(), owner)
		return err == nil && settled.Generation == bind.Generation && settled.Problem == "reconciliation-conflict" &&
			!settled.LastRead.Before(resumed.LastRead) && settled.NextAt.After(time.Now())
	})
	unbound := successJSON[todoist.SyncStatus](t, f, todoistCall("unbind", "--generation", bind.Generation)...)
	if unbound.Effective != "" || unbound.Configured != "todoist" || unbound.Setup != "pending" {
		t.Fatalf("unbinding activated implicit local execution: %+v", unbound)
	}
	jsonError(t, f.call(t, "--json", "task", "list", "--project-id", string(owner)), 1, "unsupported_backend")
	offlineMetrics := readMetrics()
	if offlineMetrics.Phases[0].StatusSeconds[tracking.StatusQueued] != verifiedMetrics.Phases[0].StatusSeconds[tracking.StatusQueued] {
		t.Fatalf("transport setup changed persisted metrics: verified=%+v offline=%+v", verifiedMetrics, offlineMetrics)
	}
	boundAgain := successJSON[todoist.SyncStatus](t, f, todoistCall("bind", "--remote-project", "test-project", "--origin", p.server.URL,
		"--section", "backlog=test-backlog", "--section", "shaping=test-shaping", "--section", "build=test-build",
		"--section", "qa=test-qa", "--section", "ship=test-ship", "--section", "tad=test-tad")...)
	if boundAgain.Generation == bind.Generation {
		t.Fatal("rebind reused stale generation")
	}
	eventuallyTodoist(t, func() bool {
		seen, err := client.TodoistStatus(t.Context(), owner)
		return err == nil && seen.Effective == "todoist" && seen.Problem == "reconciliation-conflict"
	})
	rows = list().Items
	if len(rows) != 2 || rows[0].ID != inbound.ID && rows[1].ID != inbound.ID {
		t.Fatalf("rebind lost established provider identities: %+v", rows)
	}
	if _, err := client.TodoistStatus(t.Context(), "invalid"); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("daemon accepted invalid scope: %v", err)
	}
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), []byte("malformed"), 0600))
	if _, err := client.TodoistStatus(t.Context(), owner); !errors.Is(err, daemon.ErrServer) {
		t.Fatalf("daemon hid invalid settings: %v", err)
	}
	if out := f.call(t, todoistCall("status")...); out.code == 0 {
		t.Fatalf("CLI hid invalid settings: %+v", out)
	}
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), configured, 0600))
	human := f.call(t, todoistCall("status")...)
	if human.code != 0 || !strings.Contains(human.out, "Sync problem reconciliation-conflict") {
		t.Fatalf("human status lost unresolved conflict: %+v", human)
	}
	t.Log("authenticated Todoist binding, original task and comment provenance, and immutable creation UUID survived an actual daemon crash and restart")
}

type todoistFixture struct {
	mu        sync.Mutex
	server    *httptest.Server
	firstSend chan struct{}
	writes    []string
	creates   int
	changed   bool
	created   map[string]any
}

func newTodoistFixture(t *testing.T) *todoistFixture {
	t.Helper()
	p := &todoistFixture{firstSend: make(chan struct{})}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-recovery-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		project := map[string]any{"id": "test-project", "name": "Remote fixture", "is_deleted": false, "is_archived": false}
		sections := make([]any, 0, 6)
		for _, phase := range []string{"Backlog", "Shaping", "Build", "QA", "Ship", "TAD"} {
			sections = append(sections, map[string]any{"id": "test-" + strings.ToLower(phase), "project_id": "test-project", "name": phase, "is_deleted": false, "is_archived": false})
		}
		row := map[string]any{"id": "fixture-report", "project_id": "test-project", "section_id": "test-backlog", "parent_id": nil,
			"content": "Remote report", "description": "remote original", "priority": 4, "labels": []string{"shipit-status-v1-queued", "customer"},
			"checked": false, "is_deleted": false}
		note := map[string]any{"id": "fixture-note", "item_id": "fixture-report", "posted_uid": "other-user", "content": "first note", "is_deleted": false}
		reply := func(value any) {
			if err := json.NewEncoder(w).Encode(value); err != nil && r.Context().Err() == nil {
				t.Error(err)
			}
		}
		switch r.URL.Path {
		case "/api/v1/projects/test-project":
			reply(project)
		case "/api/v1/sections":
			reply(map[string]any{"results": sections, "next_cursor": nil})
		case "/api/v1/tasks/fixture-report":
			reply(row)
		case "/api/v1/sync":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				http.Error(w, "invalid form", http.StatusBadRequest)
				return
			}
			if r.Form.Get("resource_types") == `["user"]` {

				reply(map[string]any{"user": map[string]any{"id": "fixture-user"}})
				return
			}
			commands := r.Form.Get("commands")
			if commands == "" {
				full := r.Form.Get("sync_token") == "*"
				p.mu.Lock()
				if p.changed {
					row["description"], row["section_id"], row["checked"] = "remote edit", "test-ship", true
					note["content"] = "edited note"
				}
				tasks := []any{row}
				if p.created != nil {
					tasks = append(tasks, p.created)
				}
				p.mu.Unlock()
				reply(map[string]any{"full_sync": full, "sync_token": "fixture-token", "projects": []any{project},
					"sections": sections, "items": tasks, "notes": []any{note}})
				return
			}
			var batch []struct {
				Kind string         `json:"type"`
				UUID string         `json:"uuid"`
				Temp string         `json:"temp_id"`
				Args map[string]any `json:"args"`
			}
			if json.Unmarshal([]byte(commands), &batch) != nil || len(batch) != 1 || batch[0].Kind != "item_add" {
				t.Errorf("unexpected synthetic command %s", commands)
				http.Error(w, "wrong operation", http.StatusBadRequest)
				return
			}
			command := batch[0]
			p.mu.Lock()
			p.writes = append(p.writes, commands)
			first := p.created == nil
			if first {
				p.creates++
				p.created = command.Args
				p.created["id"], p.created["parent_id"], p.created["checked"], p.created["is_deleted"] = "fixture-created", nil, false, false
				close(p.firstSend)
			}
			p.mu.Unlock()
			if first {
				<-r.Context().Done()
				return
			}
			reply(map[string]any{"sync_status": map[string]string{command.UUID: "ok"}, "temp_id_mapping": map[string]string{command.Temp: "fixture-created"}})
		default:
			http.NotFound(w, r)
		}
	}))
	return p
}

func eventuallyTodoist(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("Todoist reconciliation did not reach expected durable state")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func launchTodoistDaemon(t *testing.T, f cliFixture) func(syscall.Signal) {
	t.Helper()
	process := f.command(t, "daemon")
	sessionOK(t, process.Start())
	exited := make(chan error, 1)
	go func() { exited <- process.Wait() }()
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = process.Process.Kill()
			<-exited
		}
	})
	client := daemon.Client{RuntimeDir: f.run}
	eventuallyTodoist(t, func() bool { _, err := client.Health(t.Context()); return err == nil })
	return func(signal syscall.Signal) {
		t.Helper()
		sessionOK(t, process.Process.Signal(signal))
		select {
		case err := <-exited:
			stopped = true
			if signal == syscall.SIGKILL && err == nil || signal == syscall.SIGTERM && err != nil {
				t.Fatalf("unexpected daemon exit after %s: %v", signal, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("daemon did not exit")
		}
	}
}

func TestTodoistCLIArguments(t *testing.T) {
	f := newCLIFixture(t)
	for _, args := range [][]string{
		{"project", "todoist", "no-such-command"},
		{"project", "todoist", "status", "--unexpected"},
		{"project", "todoist", "status", "--project-id", "arbitrary", "--repo", "."},
		{"project", "todoist", "status", "--project-id", "invalid-project"},
		{"project", "todoist", "bind", "--section", "missing-assignment"},
		{"project", "todoist", "bind", "--section", "qa=id", "--section", "qa=duplicate"},
		{"project", "todoist", "resolve", "--project-id", strings.Repeat("a", 64), "--version", "not-numeric"},
	} {
		got := f.call(t, args...)
		if got.code == 0 {
			t.Fatalf("invalid command accepted: %v %+v", args, got)
		}
	}
	for _, args := range [][]string{{"project", "todoist", "--help"}, {"project", "todoist", "resolve", "--help"}, {"project", "settings", "--help"}} {
		if got := f.call(t, args...); got.code != 0 || !strings.Contains(got.out, "Usage:") {
			t.Fatalf("usage missing for %v: %+v", args, got)
		}
	}
}

func TestTodoistCLIArgumentsShowObservedContent(t *testing.T) {
	formatted := formatTodoistIssue(todoist.Issue{Content: &tracking.TaskDraft{
		Title: "Conflicting title", Description: "First line\nSecond line", Priority: 2, Labels: []string{"customer"},
	}})
	if !strings.Contains(formatted, `Observed title "Conflicting title", description "First line\nSecond line", priority 2, labels ["customer"]`) {
		t.Fatalf("content issue did not show literal field values: %s", formatted)
	}
}

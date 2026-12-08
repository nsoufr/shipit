package daemon

import (
	"bytes"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestQABaselineDaemonReportsMissingRoute(t *testing.T) {
	f := newResourceFixture(t)
	cfg := layout(t)
	cfg.ConfigFile = filepath.Join(t.TempDir(), "settings.json")
	check(t, os.WriteFile(cfg.ConfigFile, []byte(`{"version":1}`), 0600))
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(f.owner, tracking.ProjectDraft{Name: "QA fixture"})
	check(t, err)
	_, err = local.EnableProjectExecution(f.owner, 0, "operator")
	check(t, err)
	task, err := local.CreateExternalReview(f.owner, tracking.NewTask{Title: "QA fixture"},
		tracking.PRRevision{Identity: "fixture/qa#1", Revision: f.commit})
	check(t, err)
	check(t, db.Close())

	cancel, done := start(t, cfg)
	defer func() {
		cancel()
		stopped(t, done)
	}()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		page, err := client.ListInboxEntries(t.Context(), f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
		check(t, err)
		for _, entry := range page.Items {
			if strings.Contains(entry.ActionHint, "roles.qa") && entry.TaskID == task.ID {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("QA task %s has no actionable missing roles.qa notice", task.ID)
}

type qaDaemonFixture struct {
	*resourceFixture
	cfg         Config
	task        tracking.Task
	head        string
	remote      string
	changed     string
	publication *qaFixturePublication
}

func newQADaemonFixture(t *testing.T) qaDaemonFixture {
	t.Helper()
	return newQADaemonFixtureWithReport(t, "")
}

func newQADaemonFixtureWithReport(t *testing.T, originalReport string) qaDaemonFixture {
	t.Helper()
	return prepareQADaemonFixture(t, originalReport, false)
}

func prepareQADaemonFixture(t *testing.T, originalReport string, intake bool) qaDaemonFixture {
	t.Helper()
	f := newResourceFixture(t)
	remote := filepath.Join(t.TempDir(), "upstream.git")
	contributor := filepath.Join(t.TempDir(), "contributor")
	fixtureGit(t, f.repo, "init", "--bare", "--template=", remote)
	fixtureGit(t, f.repo, "push", remote, f.commit+":refs/heads/main")
	fixtureGit(t, f.repo, "clone", "--branch=main", remote, contributor)
	check(t, os.WriteFile(filepath.Join(contributor, "payload"), []byte("contributor payload\n"), 0600))
	check(t, os.WriteFile(filepath.Join(contributor, "Makefile"), []byte("check:\n\t@cat payload\n"), 0600))
	check(t, os.WriteFile(filepath.Join(contributor, "AGENTS.md"), []byte("Run make check for the full baseline.\nAn unavailable required check is reproduced in the fault fixture with sh fail-check.\n"), 0600))
	check(t, os.WriteFile(filepath.Join(contributor, "fail-check"), []byte("exit 3\n"), 0600))
	fixtureGit(t, contributor, "add", "payload", "Makefile", "AGENTS.md", "fail-check")
	fixtureGit(t, contributor, "commit", "-m", "Contributor change")
	head := fixtureGit(t, contributor, "rev-parse", "HEAD")
	fixtureGit(t, contributor, "push", remote, head+":refs/pull/1/head")

	cfg := layout(t)
	cfg.ConfigFile = filepath.Join(t.TempDir(), "settings.json")
	settings := fmt.Sprintf(`{"version":1,"roles":{"qa":{"harness":"codex","model":"qa-model"}},"projects":{%q:{"build_scm":{"repository":{"owner":"fixture","name":"qa","id":24},"author_id":71,"base_branch":"configured-build-target","token_env":"SHIPIT_BUILD_TOKEN_QA"}}}}`, f.owner)
	check(t, os.WriteFile(cfg.ConfigFile, []byte(settings), 0600))
	const token = qaFixtureToken
	t.Setenv("SHIPIT_BUILD_TOKEN_QA", token)
	changed := filepath.Join(t.TempDir(), "head-drift")
	publication := &qaFixturePublication{actor: 71, prAuthor: 72}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+token {
			publication.mu.Lock()
			expected := publication.badCredential
			publication.mu.Unlock()
			if !expected {
				t.Errorf("unexpected QA authentication for %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if publication.serve(t, w, r) {
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("unexpected QA request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/user":
			publication.mu.Lock()
			actor := publication.actor
			publication.mu.Unlock()
			fmt.Fprintf(w, `{"id":%d}`, actor)
		case "/repos/fixture/qa":
			fmt.Fprint(w, `{"id":24,"full_name":"fixture/qa"}`)
		case "/repos/fixture/qa/git/ref/heads/main":
			fmt.Fprintf(w, `{"ref":"refs/heads/main","object":{"type":"commit","sha":%q}}`, f.commit)
		case "/repos/fixture/qa/pulls/1":
			publication.mu.Lock()
			beforePull := publication.beforePull
			publication.beforePull = nil
			prAuthor := publication.prAuthor
			observePull := publication.observePull
			publication.mu.Unlock()
			if beforePull != nil {
				beforePull()
			}
			if observePull != nil && observePull(w, r) {
				return
			}
			current, base := head, f.commit
			if status, err := os.ReadFile(changed); err == nil {
				if string(status) == "unavailable" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if string(status) == "base" {
					base = head
				} else {
					current = f.commit
				}
			}
			fmt.Fprintf(w, `{"id":42,"number":1,"title":"Contributed change","body":%q,"user":{"id":%d,"login":"contributor"},"state":"open","merged":false,"draft":false,"head":{"ref":"contributor","sha":%q,"repo":{"id":25,"full_name":"fork/qa"}},"base":{"ref":"main","sha":%q,"repo":{"id":24,"full_name":"fixture/qa"}}}`, originalReport, prAuthor, current, base)
		case "/repos/fixture/qa/issues/26":
			w.WriteHeader(http.StatusNotFound)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(server.Close)
	cfg.BuildTransport = BuildTransport{API: server.URL, BareRepository: remote}
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	local := tracking.NewLocal(db, nil)
	identity, err := project.Discover(t.Context(), f.repo)
	check(t, err)
	_, err = local.CreateProject(f.owner, tracking.ProjectDraft{Name: "QA fixture"})
	check(t, err)
	_, err = local.EnsureProjectRepository(identity)
	check(t, err)
	var task tracking.Task
	if !intake {
		_, err = local.EnableProjectExecution(f.owner, 0, "operator")
		check(t, err)
		task, err = local.CreateExternalReview(f.owner, tracking.NewTask{Title: "QA fixture", OriginalReport: originalReport},
			tracking.PRRevision{Identity: "fixture/qa#1", Revision: head})
		check(t, err)
	}
	check(t, db.Close())
	return qaDaemonFixture{resourceFixture: f, cfg: cfg, task: task, head: head, remote: remote, changed: changed, publication: publication}
}

type qaFixturePublication struct {
	mu            sync.Mutex
	actor         int64
	prAuthor      int64
	enabled       bool
	lost          bool
	hideComments  bool
	badCredential bool
	beforePull    func()
	observePull   func(http.ResponseWriter, *http.Request) bool
	afterReport   func()
	comments      []map[string]any
	reviews       []map[string]any
}

func (p *qaFixturePublication) serve(t *testing.T, w http.ResponseWriter, r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	var destination *[]map[string]any
	var parent, link string
	status := http.StatusOK
	switch r.URL.Path {
	case "/repos/fixture/qa/issues/1/comments":
		destination, parent, link = &p.comments, "/repos/fixture/qa/issues/1", "issue_url"
		status = http.StatusCreated
	case "/repos/fixture/qa/pulls/1/reviews":
		destination, parent, link = &p.reviews, "/repos/fixture/qa/pulls/1", "pull_request_url"
	default:
		return false
	}
	if r.Method == http.MethodGet {
		if p.hideComments && destination == &p.comments {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		list := *destination
		if list == nil {
			list = []map[string]any{}
		}
		_, err := w.Write([]byte(qaJSON(t, list)))
		if err != nil {
			t.Error(err)
		}
		return true
	}
	if !p.enabled || r.Method != http.MethodPost {
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	var input struct {
		Body   string `json:"body"`
		Commit string `json:"commit_id"`
		Event  string `json:"event"`
	}
	if err := json.UnmarshalRead(r.Body, &input); err != nil {
		t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return true
	}
	item := map[string]any{"id": 100 + len(*destination), "user": map[string]any{"id": 71},
		"body": input.Body, link: "http://" + r.Host + parent}
	if destination == &p.reviews {
		if input.Event != "APPROVE" {
			t.Errorf("unexpected review event: %s", input.Event)
		}
		item["state"], item["commit_id"] = "APPROVED", input.Commit
	}
	*destination = append(*destination, item)
	if p.afterReport != nil && destination == &p.comments {
		p.afterReport()
	}
	if p.lost && destination == &p.comments {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
		} else {
			_ = conn.Close()
		}
		return true
	}
	w.WriteHeader(status)
	_, err := w.Write([]byte(qaJSON(t, item)))
	if err != nil {
		t.Error(err)
	}
	return true
}

func TestQABaselineAcquiresFreshForkHead(t *testing.T) {
	f := newQADaemonFixture(t)
	marker := filepath.Join(t.TempDir(), "harness-launched")
	f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+`test "$1" = exec
test "$5" = --model=qa-model
/bin/cat >/dev/null
test "$(git rev-parse HEAD)" = `+codexShellLiteral(f.head)+`
test "$(cat payload)" = "contributor payload"
printf '%s\n' "$PWD" > `+codexShellLiteral(marker+".tmp")+`
/bin/mv `+codexShellLiteral(marker+".tmp")+` `+codexShellLiteral(marker)+`
printf '%s' `+codexShellLiteral(codexFixtureStart+codexFixtureComplete)+`
`)
	cancel, done := start(t, f.cfg)
	defer func() {
		cancel()
		stopped(t, done)
	}()
	waitBuildMarker(t, marker)
	dir, err := os.ReadFile(marker)
	check(t, err)
	workspace := strings.TrimSpace(string(dir))
	if !strings.HasPrefix(workspace, filepath.Join(f.cfg.DataDir, workspaceDirectory)+string(os.PathSeparator)) ||
		fixtureGit(t, f.repo, "rev-parse", "HEAD") != f.commit ||
		fixtureGit(t, f.remote, "rev-parse", "refs/pull/1/head") != f.head {
		t.Fatalf("unexpected QA workspace or changed source: %q", workspace)
	}
}

func qaJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	check(t, err)
	return string(data)
}

func qaCodexCheck(t *testing.T, head, command, outcome string, before, after string) string {
	t.Helper()
	const workspace = "SHIPIT_FIXTURE_WORKSPACE"
	wrapper := qaWrappedCommand(command, workspace, head)
	payload, exit := "contributor payload\n", 0
	if outcome == "failure" {
		payload, exit = "", 3
	}
	receipt := fmt.Sprintf("%s%d %d\n%s%s", qaReceiptStart, exit, len(payload), payload, qaReceiptEnd)
	published := receipt
	report := qaReport{
		Head:      head,
		Checks:    []qaCheck{{qaSource: qaSource{Path: "AGENTS.md", Line: 1}, Command: command, ToolID: "test-check"}},
		Omissions: []qaOmission{},
	}
	wireCommand := wrapper
	switch outcome {
	case "failure":
		report.Checks[0].Line = 2
	case "truncated":
		published = strings.TrimSuffix(receipt, qaReceiptEnd)
	case "unavailable":
		report.Checks = []qaCheck{}
		report.Omissions = []qaOmission{{qaSource: qaSource{Path: "Makefile", Line: 1}, Reason: "Required service missing"}}
	case "unsourced":
		report.Checks[0].Line = 300
	case "spoofed":
		wireCommand = "printf " + qaShellQuote(published)
	}
	var lifecycle string
	switch outcome {
	case "stable lifecycle", "equivalent rendering", "conflicting start", "conflicting update":
		startCommand, updatedCommand := wrapper, wrapper
		switch outcome {
		case "equivalent rendering":
			updatedCommand = "/bin/bash -lc " + qaShellQuote(wrapper)
		case "conflicting start":
			startCommand = qaWrappedCommand("make different", workspace, head)
		case "conflicting update":
			updatedCommand = qaWrappedCommand(command, workspace, strings.Repeat("b", 40))
		}
		for _, frame := range []struct{ event, command string }{
			{"item.started", startCommand}, {"item.updated", updatedCommand},
		} {
			lifecycle += qaJSON(t, map[string]any{"type": frame.event, "item": map[string]any{
				"type": "command_execution", "id": "test-check", "command": frame.command, "status": "in_progress",
			}}) + "\n"
		}
	}
	item := qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "command_execution", "id": "test-check", "command": wireCommand,
		"aggregated_output": published, "exit_code": 0, "status": "completed",
	}})
	answer := qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "agent_message", "id": "answer", "text": qaJSON(t, report),
	}})
	return "/bin/cat >/dev/null\n" + before + "\n" +
		"command=$(printf '%s' " + codexShellLiteral(wrapper) + " | sed \"s|" + workspace + "|$PWD|g\")\n" +
		"actual=$(sh -c \"$command\"; printf x)\n" +
		"test \"$actual\" = " + codexShellLiteral(receipt+"x") + "\n" +
		after + "\n" +
		"printf '%s' " + codexShellLiteral(codexFixtureStart+lifecycle+item+"\n"+answer+"\n"+codexFixtureComplete) +
		" | sed \"s|" + workspace + "|$PWD|g\"\n"
}

func waitQAEvidence(t *testing.T, f qaDaemonFixture, client Client) qaBaselineEvidence {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		page, err := client.ListArtifacts(t.Context(), f.owner, f.task.ID, tracking.PageRequest{})
		check(t, err)
		for _, artifact := range page.Items {
			if artifact.Title != "Repository QA baseline evidence" {
				continue
			}
			var output bytes.Buffer
			_, err := client.ExportArtifact(t.Context(), f.owner, f.task.ID, artifact.ID, artifact.Version, &output)
			check(t, err)
			var result qaBaselineEvidence
			check(t, json.Unmarshal(output.Bytes(), &result))
			return result
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("QA baseline did not retain normalized evidence")
	return qaBaselineEvidence{}
}

func TestQABaselineSmoke(t *testing.T) {
	for _, scenario := range []string{"success", "failure", "truncated", "unavailable", "unsourced", "spoofed", "dirty", "head changed"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			marker := filepath.Join(t.TempDir(), "launches")
			before := "printf '%s\\n' \"$PWD\" >> " + codexShellLiteral(marker)
			command, after := "make check", "mkdir generated"
			expected := tracking.QABaselineIncomplete
			status := tracking.StatusFailed
			wantHead := f.head
			var release string
			switch scenario {
			case "success":
				expected, status = tracking.QABaselineSucceeded, tracking.StatusRunning
			case "failure":
				command = "sh fail-check"
				expected = tracking.QABaselineFailed
			case "dirty":
				after = "printf 'source edit' >payload"
			case "head changed":
				expected, status, wantHead = tracking.QABaselineSuperseded, tracking.StatusQueued, f.commit
				release = marker + ".release"
				before += "\nwhile test ! -f " + codexShellLiteral(release) + "; do /bin/sleep 0.05; done"
				after = "touch " + codexShellLiteral(f.changed)
			}
			script := qaCodexCheck(t, f.head, command, scenario, before, after)
			f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+script)
			cancel, done := start(t, f.cfg)
			client := Client{RuntimeDir: f.cfg.RuntimeDir}
			if release != "" {
				// Let the admitted baseline finish while keeping fresh execution paused.
				waitQAFixtureFile(t, marker, "\n")
				control, err := client.GetProjectExecution(t.Context(), f.owner)
				check(t, err)
				_, err = client.PauseProjectExecution(t.Context(), f.owner, control.Revision, "Fixture operator")
				check(t, err)
				check(t, os.WriteFile(release, nil, 0600))
			}
			evidence := waitQAEvidence(t, f, client)
			if evidence.Subject.Head.SHA != f.head || evidence.Subject.Head.Repository.ID != 25 ||
				evidence.Subject.Base.SHA != f.commit || evidence.Subject.Base.Repository.ID != 24 ||
				evidence.Outcome != expected || evidence.Raw == nil {
				t.Fatalf("incorrect revision-scoped evidence: %+v", evidence)
			}
			if scenario == "success" || scenario == "failure" {
				check := evidence.Checks[0]
				if check.ExitCode == nil || check.Command != command ||
					(scenario == "success" && (check.Line != 1 || *check.ExitCode != 0 || check.OutputBytes != len("contributor payload\n"))) ||
					(scenario == "failure" && (check.Line != 2 || *check.ExitCode != 3)) {
					t.Fatalf("missing actual check receipt: %+v", check)
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			if release != "" {
				deadline = time.Now().Add(6 * time.Second)
			}
			var task tracking.Task
			for time.Now().Before(deadline) {
				var err error
				task, err = client.GetTask(t.Context(), f.owner, f.task.ID)
				check(t, err)
				if task.Status == status && task.PR.Revision == wantHead {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if task.Phase != tracking.PhaseQA || task.Status != status || task.PR.Revision != wantHead ||
				task.Plan != (tracking.PlanVersion{}) || task.DecisionVersion != 0 || task.BuildDecisionVersion != 0 ||
				!task.ExternalReview || task.OriginalReport != f.task.OriginalReport || release != "" && task.PRHeadRevision == 0 {
				t.Fatalf("baseline changed QA verdict or invented history: %+v", task)
			}
			if scenario == "success" {
				_, err := client.TransitionTask(t.Context(), f.owner, task.ID, task.Revision, tracking.ReportQAPass, task.Plan, task.PR)
				wantError(t, err, tracking.ErrConflict)
			}
			cancel()
			stopped(t, done)
			cancel, done = start(t, f.cfg)
			if release != "" {
				control, err := client.GetProjectExecution(t.Context(), f.owner)
				check(t, err)
				queued, err := client.GetTask(t.Context(), f.owner, f.task.ID)
				check(t, err)
				if control.State != tracking.ExecutionPaused || queued.Phase != tracking.PhaseQA || queued.Status != tracking.StatusQueued ||
					queued.PR != task.PR || queued.PRHeadRevision != task.PRHeadRevision || queued.Revision != task.Revision {
					t.Fatalf("restart lost the paused fresh head: %+v %+v", control, queued)
				}
			}
			cancel()
			stopped(t, done)

			calls, err := os.ReadFile(marker)
			check(t, err)
			if strings.Count(string(calls), "\n") != 1 || fixtureGit(t, f.repo, "rev-parse", "HEAD") != f.commit ||
				fixtureGit(t, f.remote, "rev-parse", "refs/pull/1/head") != f.head {
				t.Fatalf("changed contributor source or relaunched baseline: %q", calls)
			}
			db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
			check(t, err)
			defer db.Close()
			local := tracking.NewLocal(db, nil)
			rows, err := local.ListQABaselines(tracking.PageRequest{})
			check(t, err)
			if len(rows.Items) != 1 || rows.Items[0].Outcome != expected {
				t.Fatalf("unexpected baseline ledger after restart: %+v", rows)
			}
			run, err := local.GetRun(f.owner, rows.Items[0].RunID)
			check(t, err)
			proof, err := local.GetHarnessExecution(f.owner, run.ID)
			check(t, err)
			if !proof.CapacityReleased {
				t.Fatal("stopped baseline did not release capacity")
			}
		})
	}
}

func TestQABaselineCodexCommandLifecycle(t *testing.T) {
	for _, scenario := range []struct {
		name string
		want tracking.QABaselineOutcome
	}{
		{"conflicting start", tracking.QABaselineIncomplete},
		{"conflicting update", tracking.QABaselineIncomplete},
		{"stable lifecycle", tracking.QABaselineSucceeded},
		{"equivalent rendering", tracking.QABaselineSucceeded},
		{"completion only", tracking.QABaselineSucceeded},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newQADaemonFixture(t)
			script := qaCodexCheck(t, f.head, "make check", scenario.name, "", "")
			f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+script)
			cancel, done := start(t, f.cfg)
			defer func() {
				cancel()
				stopped(t, done)
			}()
			evidence := waitQAEvidence(t, f, Client{RuntimeDir: f.cfg.RuntimeDir})
			if evidence.Outcome != scenario.want || evidence.Raw == nil || len(evidence.Checks) != 1 {
				t.Fatalf("expected %s with retained native evidence: %+v", scenario.want, evidence)
			}
			receipt := evidence.Checks[0]
			if scenario.want == tracking.QABaselineIncomplete {
				if receipt.ExitCode != nil || receipt.Gap == "" {
					t.Fatalf("conflicting command lost its verification gap: %+v", receipt)
				}
			} else if receipt.ExitCode == nil || *receipt.ExitCode != 0 || receipt.OutputBytes != len("contributor payload\n") {
				t.Fatalf("consistent command lost its actual check receipt: %+v", receipt)
			}
		})
	}
}

func TestQABaselineClaudeExecutesFullBaselineWithExactRoute(t *testing.T) {
	f := newQADaemonFixture(t)
	settings, err := os.ReadFile(f.cfg.ConfigFile)
	check(t, err)
	configured := strings.Replace(string(settings), "\"harness\":\"codex\",\"model\":\"qa-model\"",
		"\"harness\":\"claude-code\",\"model\":\""+claudeFixtureModel+"\"", 1)
	check(t, os.WriteFile(f.cfg.ConfigFile, []byte(configured), 0600))
	const cwd = "SHIPIT_FIXTURE_WORKSPACE"
	wrapper := qaWrappedCommand("make check", cwd, f.head)
	payload := "contributor payload\n"
	receipt := fmt.Sprintf("%s0 %d\n%s%s", qaReceiptStart, len(payload), payload, qaReceiptEnd)
	result := qaJSON(t, qaReport{Head: f.head,
		Checks:    []qaCheck{{qaSource: qaSource{Path: "AGENTS.md", Line: 1}, Command: "make check", ToolID: "toolu_check"}},
		Omissions: []qaOmission{}})
	output := claudeInit(t, 1, cwd, claudeFixtureModel, "acceptEdits") +
		claudeFrame(t, 2, "assistant", map[string]any{"parent_tool_use_id": nil, "message": map[string]any{
			"id": "msg_qa", "type": "message", "role": "assistant", "model": claudeFixtureModel,
			"content": []any{map[string]any{"type": "tool_use", "id": "toolu_check", "name": "Bash", "input": map[string]any{"command": wrapper}}}}}) +
		claudeFrame(t, 3, "user", map[string]any{"parent_tool_use_id": nil, "tool_use_result": map[string]any{"stdout": receipt}, "message": map[string]any{
			"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_check", "is_error": false, "content": receipt}}}}) +
		claudeResult(t, 4, 0, "success", map[string]any{"result": result})
	script := "test \"$5\" = --permission-mode=acceptEdits\n" +
		"test \"$7\" = --model=" + claudeFixtureModel + "\n" +
		"test -z \"${SHIPIT_BUILD_TOKEN_QA-}\"\n" +
		"/bin/cat >/dev/null\n" +
		"command=$(printf '%s' " + codexShellLiteral(wrapper) + " | sed \"s|" + cwd + "|$PWD|g\")\n" +
		"actual=$(sh -c \"$command\"; printf x)\n" +
		"test \"$actual\" = " + codexShellLiteral(receipt+"x") + "\n" +
		"printf '%s' " + codexShellLiteral(output) + " | sed \"s|" + cwd + "|$PWD|g\"\n"
	adapter := claudeFixture(t, script)
	invocation, err := adapter.Invocation(harness.ClaudeRequest{Model: claudeFixtureModel, Prompt: "fixture", Timeout: time.Minute})
	check(t, err)
	f.cfg.nativeClaudePath = invocation.Executable
	cancel, done := start(t, f.cfg)
	defer func() { cancel(); stopped(t, done) }()
	evidence := waitQAEvidence(t, f, Client{RuntimeDir: f.cfg.RuntimeDir})
	if evidence.Outcome != tracking.QABaselineSucceeded || len(evidence.Checks) != 1 ||
		evidence.Checks[0].ExitCode == nil || *evidence.Checks[0].ExitCode != 0 || evidence.Checks[0].OutputBytes != len(payload) {
		t.Fatalf("missing native Claude baseline execution: %+v", evidence)
	}
}

func TestQABaselineSameHeadRetryCreatesDistinctProcessAndWorkspace(t *testing.T) {
	f := newQADaemonFixture(t)
	log := filepath.Join(t.TempDir(), "launches")
	before := "printf '%s\\n' \"$PWD\" >> " + codexShellLiteral(log)
	f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+qaCodexCheck(t, f.head, "make check", "truncated", before, ""))
	cancel, done := start(t, f.cfg)
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	first := waitQAEvidence(t, f, client)
	if first.Outcome != tracking.QABaselineIncomplete {
		t.Fatalf("first baseline should require retry: %+v", first)
	}
	retried := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		task, err := client.GetTask(t.Context(), f.owner, f.task.ID)
		check(t, err)
		if task.Status == tracking.StatusFailed {
			// Pause while switching fixture binaries so both decisions use only their intended route.
			_, err = client.PauseProjectExecution(t.Context(), f.owner, 1, "Human")
			check(t, err)
			decision, err := client.RecordHumanDecision(t.Context(), f.owner, task.ID, task.Revision,
				tracking.DecisionInput{Action: tracking.RetryQA, Actor: "Human", PR: task.PR})
			check(t, err)
			if decision.Task.PR != task.PR || decision.Task.DecisionVersion != task.DecisionVersion+1 {
				t.Fatalf("retry changed the pinned subject: %+v", decision)
			}
			retried = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	stopped(t, done)
	if !retried {
		t.Fatal("positive-stop baseline did not reach explicit retry state")
	}
	secondSession := "f199a213-81c0-7800-8aa1-bbab2a035a53"
	script := strings.ReplaceAll(qaCodexCheck(t, f.head, "make check", "success", before, ""), codexFixtureThread, secondSession)
	f.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+script)
	cancel, done = start(t, f.cfg)
	_, err := client.EnableProjectExecution(t.Context(), f.owner, 2, "Human")
	check(t, err)
	deadline = time.Now().Add(4 * time.Second)
	complete := false
	for time.Now().Before(deadline) {
		page, err := client.ListArtifacts(t.Context(), f.owner, f.task.ID, tracking.PageRequest{})
		check(t, err)
		count := 0
		for _, item := range page.Items {
			if item.Title == "Repository QA baseline evidence" {
				count++
			}
		}
		if count == 2 {
			complete = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	stopped(t, done)
	if !complete {
		t.Fatal("explicit same-head retry did not create its own evidence")
	}
	raw, err := os.ReadFile(log)
	check(t, err)
	dirs := strings.Fields(string(raw))
	if len(dirs) != 2 || dirs[0] == dirs[1] {
		t.Fatalf("required two unique owned workspaces: %q", raw)
	}
	db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
	check(t, err)
	defer db.Close()
	local := tracking.NewLocal(db, nil)
	rows, err := local.ListQABaselines(tracking.PageRequest{})
	check(t, err)
	if len(rows.Items) != 2 {
		t.Fatalf("expected two authorized attempts: %+v", rows)
	}
	for _, row := range rows.Items {
		if row.Subject.Head.SHA != f.head {
			t.Fatalf("retry switched tested head: %+v", row)
		}
		proof, err := local.GetHarnessExecution(f.owner, row.RunID)
		check(t, err)
		wantSession, wantOutcome := codexFixtureThread, tracking.QABaselineIncomplete
		if row.DecisionVersion == 1 {
			wantSession, wantOutcome = secondSession, tracking.QABaselineSucceeded
		}
		if row.Outcome != wantOutcome || proof.Completion.Result.Continuation.SessionID != wantSession {
			t.Fatalf("retry reused proof or conversation: %+v / %+v", row, proof)
		}
	}
}

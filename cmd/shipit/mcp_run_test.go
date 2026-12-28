package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/mcp"
	"github.com/contribyard/shipit/internal/tracking"
)

// mcpHarnessEnv names the evidence directory of TestMCPHarnessProcess.
const mcpHarnessEnv = "SHIPIT_TEST_MCP_HARNESS"

// codexServerEnvironment is every variable Codex 0.174.0 gives an MCP
// server on Unix before the ones its registration names.
var codexServerEnvironment = []string{"HOME", "LOGNAME", "PATH", "SHELL", "USER", "__CF_USER_TEXT_ENCODING", "LANG", "LC_ALL", "TERM", "TMPDIR", "TZ"}

// mcpHarnessEvidence is what the synthetic Codex observed.
type mcpHarnessEvidence struct {
	Registration map[string]any `json:"registration"`
	// CredentialInArgs says that an argument of Codex held the credential.
	CredentialInArgs bool     `json:"credential_in_args"`
	ServerEnv        []string `json:"server_env"`
	Probe            int      `json:"probe"`
	Protocol         string   `json:"protocol"`
	Tools            []string `json:"tools"`

	Card      tracking.Task                           `json:"card"`
	Artifacts tracking.Page[tracking.ArtifactVersion] `json:"artifacts"`
	Versions  tracking.Page[tracking.ArtifactVersion] `json:"versions"`
	Body      string                                  `json:"body"`
	Comments  tracking.Page[tracking.Comment]         `json:"comments"`
	Decisions tracking.Page[tracking.HumanDecision]   `json:"decisions"`
	Linked    tracking.Task                           `json:"linked"`
	// Relinked is what the run got when it named another pull request.
	Relinked string               `json:"relinked"`
	Entry    tracking.InboxEntry  `json:"entry"`
	Created  tracking.Task        `json:"created"`
	Moved    tracking.CardReceipt `json:"moved"`

	// Denied is what the same credential got for another card, tool by tool.
	Denied map[string]string `json:"denied"`
	// OtherExit is how the other card's server ended when its input closed.
	OtherExit int `json:"other_exit"`
	// Guarded is what the run's credential got, tool by tool, from a server
	// whose configuration names Todoist for the project, and
	// GuardedCommand what the run's own shipit command got there.
	Guarded        map[string]string `json:"guarded"`
	GuardedCommand string            `json:"guarded_command"`
	// NoCredential* is how a server of the run ended without the variable.
	NoCredentialCode   int    `json:"no_credential_code"`
	NoCredentialStdout string `json:"no_credential_stdout"`
	NoCredentialStderr string `json:"no_credential_stderr"`
}

// TestMCPHarnessProcess is a synthetic Codex: started by the daemon in
// place of codex, it reads the registration from its own arguments, starts
// the server as Codex would and calls the tools as a model would. It makes
// no model call. Without its variable it is no test.
func TestMCPHarnessProcess(t *testing.T) {
	dir := os.Getenv(mcpHarnessEnv)
	if dir == "" {
		return
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	credential := os.Getenv(daemon.FlowLeaseEnv)
	var seen mcpHarnessEvidence
	seen.Registration, seen.Denied = map[string]any{}, map[string]string{}
	for i, arg := range args {
		seen.CredentialInArgs = seen.CredentialInArgs || credential == "" || strings.Contains(arg, credential)
		key, value, _ := strings.Cut(arg, "=")
		if name, ok := strings.CutPrefix(key, "mcp_servers.shipit."); ok && i > 0 && args[i-1] == "-c" {
			var decoded any
			sessionOK(t, json.Unmarshal([]byte(value), &decoded))
			seen.Registration[name] = decoded
		}
	}
	command, _ := seen.Registration["command"].(string)
	list := func(name string) []string {
		var items []string
		values, _ := seen.Registration[name].([]any)
		for _, value := range values {
			items = append(items, value.(string))
		}
		return items
	}
	// Codex clears the server's environment and refills it from its own
	// list and from env_vars. The coverage directory is the test's.
	start := func(arguments []string, variables []string) *exec.Cmd {
		cmd := exec.Command(command, arguments...)
		cmd.Env = []string{"GORACE=atexit_sleep_ms=0"}
		if coverage := os.Getenv("SHIPIT_COVERAGE_DIR"); coverage != "" {
			cmd.Env = append(cmd.Env, "GOCOVERDIR="+coverage)
		}
		for _, name := range slices.Concat(codexServerEnvironment, variables) {
			if value, set := os.LookupEnv(name); set {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
		}
		return cmd
	}
	subjects, err := os.ReadFile(filepath.Join(dir, "subjects"))
	sessionOK(t, err)
	ids := strings.Fields(string(subjects))
	plan, other := ids[0], ids[1]

	run := start(list("args"), list("env_vars"))
	for _, entry := range run.Env {
		name, _, _ := strings.Cut(entry, "=")
		seen.ServerEnv = append(seen.ServerEnv, name)
	}
	server := startMCP(t, run)
	if reply := server.request("server/discover", map[string]any{}); reply.Error != nil {
		seen.Probe = reply.Error.Code
	}
	var initialized struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	sessionOK(t, json.Unmarshal(server.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "codex-mcp-client", "version": "0.174.0"}}).Result, &initialized))
	seen.Protocol = initialized.ProtocolVersion
	_, err = server.stdin.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))
	sessionOK(t, err)
	var listed struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	sessionOK(t, json.Unmarshal(server.request("tools/list", nil).Result, &listed))
	for _, tool := range listed.Tools {
		seen.Tools = append(seen.Tools, tool.Name)
	}

	// The reads of the run's own card.
	seen.Card = mcpOK[tracking.Task](server, "task_get", map[string]any{})
	seen.Artifacts = mcpOK[tracking.Page[tracking.ArtifactVersion]](server, "artifact_list", map[string]any{})
	seen.Versions = mcpOK[tracking.Page[tracking.ArtifactVersion]](server, "artifact_versions", map[string]any{"artifact_id": plan})
	seen.Body = mcpOK[struct {
		Body string `json:"body"`
	}](server, "artifact_read", map[string]any{"artifact_id": plan, "version": 1}).Body
	seen.Comments = mcpOK[tracking.Page[tracking.Comment]](server, "comment_list", map[string]any{})
	seen.Decisions = mcpOK[tracking.Page[tracking.HumanDecision]](server, "decision_list", map[string]any{})

	// The same credential on a server of another card is denied each call
	// by the daemon, and that server ends with its input.
	otherArgs := list("args")
	otherArgs[slices.Index(otherArgs, "--task-id")+1] = other
	denied := startMCP(t, start(otherArgs, list("env_vars")))
	for tool, arguments := range map[string]map[string]any{
		"task_get": {}, "artifact_list": {}, "comment_list": {}, "decision_list": {},
		"task_report":  {"revision": 1, "status": "complete", "summary": "Not this run's card."},
		"task_move":    {"revision": 1, "phase": "done", "status": "complete"},
		"task_link_pr": {"revision": 1, "pr_url": "https://github.com/example/widgets/pull/1"},
	} {
		seen.Denied[tool] = denied.refused("flow_credential_denied", tool, arguments).Error
	}
	seen.OtherExit = denied.end().code
	// A server of the run whose configuration names Todoist for the project
	// is refused by the guard of the commands, tool by tool, as the run's
	// own shipit command is there: the run's credential may not ask for the
	// binding.
	todoist := filepath.Join(dir, "todoist configuration")
	sessionOK(t, os.Mkdir(todoist, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(todoist, "config.json"), []byte(`{"version":1,"backend":"todoist"}`), 0600))
	guardedArgs := list("args")
	guardedArgs[slices.Index(guardedArgs, "--config-dir")+1] = todoist
	guarded := startMCP(t, start(guardedArgs, list("env_vars")))
	seen.Guarded = map[string]string{}
	for tool, arguments := range map[string]map[string]any{
		"task_get": {}, "artifact_list": {}, "comment_list": {}, "decision_list": {},
		"task_report":  {"revision": seen.Card.Revision, "status": "running", "summary": "Not with this backend."},
		"task_link_pr": {"revision": seen.Card.Revision, "pr_url": "https://github.com/example/widgets/pull/1"},
		"inbox_create": {"kind": "notification", "message": "Not with this backend."},
	} {
		seen.Guarded[tool] = guarded.refused("unsupported_backend", tool, arguments).Message
	}
	if got := guarded.end(); got.code != 0 || got.errOut != "" {
		t.Fatalf("the guarded server ended with %+v", got)
	}
	own := exec.Command(os.Getenv("SHIPIT_BIN"), "--config-dir", todoist, "--json", "task", "get", "--project-id", string(seen.Card.ProjectID), "--task-id", string(seen.Card.ID))
	own.Env = os.Environ()
	guardedCommand := runCommand(t, own)
	seen.GuardedCommand = fmt.Sprint(guardedCommand.code, " ", guardedCommand.out, guardedCommand.errOut)
	// Without the variable Codex would start the run's server in vain.
	bare := start(list("args"), nil)
	bare.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}` + "\n")
	refused := runCommand(t, bare)
	seen.NoCredentialCode, seen.NoCredentialStdout, seen.NoCredentialStderr = refused.code, refused.out, refused.errOut

	// The writes wait until the daemon confirmed the session's start.
	for wait := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "continue")); err == nil {
			break
		}
		if time.Now().After(wait) {
			t.Fatal("the test never released the writes")
		}
	}
	revision := mcpOK[tracking.Task](server, "task_get", map[string]any{}).Revision
	seen.Linked = mcpOK[tracking.Task](server, "task_link_pr", map[string]any{"revision": revision, "pr_url": "https://github.com/example/widgets/pull/82"})
	relinked, failed := server.call("task_link_pr", map[string]any{"revision": seen.Linked.Revision, "pr_url": "https://github.com/example/widgets/pull/83"})
	seen.Relinked = fmt.Sprint(failed, " ", relinked)
	seen.Entry = mcpOK[tracking.InboxEntry](server, "inbox_create", map[string]any{"kind": "findings", "message": "Found by the run.",
		"artifacts": []map[string]any{{"id": plan, "version": 1}}})
	seen.Created = mcpOK[tracking.Task](server, "task_create", map[string]any{"title": "Found by the run"})
	seen.Moved = mcpOK[tracking.CardReceipt](server, "task_move", map[string]any{"revision": seen.Linked.Revision, "phase": "intake", "status": "running", "summary": "Still working."})
	data, err := json.Marshal(seen)
	sessionOK(t, err)
	sessionOK(t, os.WriteFile(filepath.Join(dir, "evidence.tmp"), data, 0600))
	sessionOK(t, os.Rename(filepath.Join(dir, "evidence.tmp"), filepath.Join(dir, "evidence")))

	// The report ends the run: the daemon stops this session after it.
	report, failed := server.call("task_report", map[string]any{"revision": seen.Moved.Task.Revision, "status": "complete", "summary": "Reported through MCP.", "to_phase": "done"})
	sessionOK(t, os.WriteFile(filepath.Join(dir, "report.tmp"), []byte(fmt.Sprint(failed, "\n", report)), 0600))
	sessionOK(t, os.Rename(filepath.Join(dir, "report.tmp"), filepath.Join(dir, "report")))
	time.Sleep(45 * time.Second)
}

// A managed Codex run whose launch profile sets shipit_mcp is given the
// card server of its card. A synthetic Codex starts it from that
// registration and works the card through the tools alone, under the run's
// credential.
func TestMCPAutopilotRunWorksItsCardThroughTheToolsCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	bin := filepath.Join(f.root, "synthetic-providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	evidenceDir := filepath.Join(f.root, "mcp evidence")
	sessionOK(t, os.Mkdir(evidenceDir, 0700))
	helper, err := os.Executable()
	sessionOK(t, err)
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
"resume --help")
    printf '%%s\n' 'Usage: codex resume [OPTIONS] [SESSION_ID] [PROMPT]' '  --cd <DIR> Working root' '  --no-daemon Embedded'
    exit ;;
esac
test -t 0 && test -t 1 && test -t 2
test -n "$SHIPIT_FLOW_CREDENTIAL"
evidence=%s
printf 'started\n' >"$evidence/started"
%s=$evidence SHIPIT_COVERAGE_DIR=%s GOCOVERDIR="$evidence/helper-coverage" exec %s -test.run='^TestMCPHarnessProcess$' -test.v -- "$@" >"$evidence/helper.log" 2>&1
`, quoteBuildFixtureArg(evidenceDir), mcpHarnessEnv, quoteBuildFixtureArg(os.Getenv("SHIPIT_COVERAGE_DIR")), quoteBuildFixtureArg(helper))
	sessionOK(t, os.Mkdir(filepath.Join(evidenceDir, "helper-coverage"), 0700))
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700))
	server := f.command(t, "daemon")
	server.Env = append(server.Env, "PATH="+bin+":"+os.Getenv("PATH"))
	stop := startCLIDaemon(t, server, f.run)
	defer stop(syscall.SIGTERM)
	cmd := f.command(t, append([]string{"--json", "init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	owner := string(registered.Owner)
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "---\nname: inspect\ndescription: Synthetic fixture\n---\nReport work through Shipit.\n")
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"test":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}},{"name":"done"}],"done":"done"}},"projects":{"`+owner+`":{"flow":"test","launch":{"codex":{"default":{"shipit_mcp":true}}}}}}`)
	successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "on", "--phase", "intake", "--project-id", owner)
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "MCP skill card")
	other := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Other card")
	other = successJSON[tracking.CardReceipt](t, f, "task", "move", "--project-id", owner,
		"--task-id", string(other.ID), "--revision", fmt.Sprint(other.Revision), "--actor", "fixture", "--phase", "intake", "--status", "blocked").Task
	planFile := filepath.Join(evidenceDir, "fixture plan")
	sessionOK(t, os.WriteFile(planFile, []byte("The plan.\n"), 0600))
	plan := successJSON[tracking.ArtifactVersion](t, f, "task", "artifact", "create", "--project-id", owner, "--task-id", string(task.ID), "--title", "Plan", "--input", planFile)
	comment := successJSON[tracking.Comment](t, f, "task", "comment", "add", "--project-id", owner, "--task-id", string(task.ID), "--body", "A comment")
	sessionOK(t, os.WriteFile(filepath.Join(evidenceDir, "subjects"), []byte(string(plan.ID)+" "+string(other.ID)+"\n"), 0600))
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "fixture")

	waitFor := func(name string, limit time.Duration) []byte {
		t.Helper()
		for deadline := time.Now().Add(limit); ; time.Sleep(20 * time.Millisecond) {
			data, err := os.ReadFile(filepath.Join(evidenceDir, name))
			if err == nil {
				return data
			}
			if time.Now().After(deadline) {
				log, _ := os.ReadFile(filepath.Join(evidenceDir, "helper.log"))
				t.Fatalf("the synthetic Codex never wrote %s: %v\n%s", name, err, log)
			}
		}
	}
	waitFor("started", 15*time.Second)
	running := waitCLITask(t, f, registered.Owner, task.ID, tracking.StatusRunning, 15*time.Second)
	var runID tracking.RunID
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		status := taskRuns(t, f, registered.Owner, task.ID)
		for id, detail := range status.CandidateDetails {
			if detail.State == tracking.DaemonRunRunning {
				runID = id
			}
		}
		if runID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daemon did not show the live run: %+v", status)
		}
	}
	sessionOK(t, os.WriteFile(filepath.Join(evidenceDir, "continue"), nil, 0600))
	var seen mcpHarnessEvidence
	sessionOK(t, json.Unmarshal(waitFor("evidence", 60*time.Second), &seen))

	// The registration is the run's: required, approved, the credential
	// by name only, and this daemon's executable, configuration directory
	// and runtime directory.
	wantArgs := []any{"--config-dir", f.config, "--runtime-dir", f.run, "mcp", "--scope", "run", "--project-id", owner, "--task-id", string(task.ID), "--actor", "inspect"}
	if len(seen.Registration) != 5 || seen.Registration["command"] != f.binary || !slices.Equal(seen.Registration["args"].([]any), wantArgs) ||
		!slices.Equal(seen.Registration["env_vars"].([]any), []any{daemon.FlowLeaseEnv}) || seen.Registration["required"] != true ||
		seen.Registration["default_tools_approval_mode"] != "approve" || seen.CredentialInArgs {
		t.Fatalf("registration %v, credential in arguments %v", seen.Registration, seen.CredentialInArgs)
	}
	// The server had Codex's variables and the credential, and none of
	// Shipit's directory overrides: it read the daemon's configuration and
	// reached the daemon by its arguments.
	if !slices.Contains(seen.ServerEnv, daemon.FlowLeaseEnv) || slices.ContainsFunc(seen.ServerEnv, func(name string) bool {
		return strings.HasPrefix(name, "SHIPIT_") && name != daemon.FlowLeaseEnv || name == "XDG_RUNTIME_DIR"
	}) {
		t.Fatalf("server environment %q", seen.ServerEnv)
	}
	if seen.Probe != -32601 || seen.Protocol != "2025-06-18" || !slices.Equal(seen.Tools, mcp.CardTools()) {
		t.Fatalf("probe %d, protocol %q, tools %q", seen.Probe, seen.Protocol, seen.Tools)
	}
	if seen.Card.ID != task.ID || seen.Card.Title != task.Title || seen.Card.Phase != "intake" ||
		len(seen.Artifacts.Items) != 1 || seen.Artifacts.Items[0].ID != plan.ID || len(seen.Versions.Items) != 1 || seen.Body != "The plan.\n" ||
		len(seen.Comments.Items) != 1 || seen.Comments.Items[0].ID != comment.ID || len(seen.Decisions.Items) != 0 {
		t.Fatalf("reads of the run's card: %+v", seen)
	}
	// Every call about another card was denied by the daemon.
	if len(seen.Denied) != 7 || seen.OtherExit != 0 {
		t.Fatalf("another card: %v, exit %d", seen.Denied, seen.OtherExit)
	}
	if seen.NoCredentialCode != 4 || seen.NoCredentialStdout != "" || !strings.Contains(seen.NoCredentialStderr, daemon.FlowLeaseEnv) {
		t.Fatalf("without the credential: exit %d, stdout %q, stderr %q", seen.NoCredentialCode, seen.NoCredentialStdout, seen.NoCredentialStderr)
	}
	// The writes are the run's: its skill is the actor and the link is all
	// that changed on the card.
	if seen.Linked.PRURL != "https://github.com/example/widgets/pull/82" || seen.Linked.Title != task.Title || seen.Linked.Revision != running.Revision+1 ||
		seen.Entry.TaskID != task.ID || seen.Entry.Provenance != (tracking.Provenance{Source: tracking.SourceHarness, Author: "inspect"}) ||
		!slices.Equal(seen.Entry.Artifacts, []tracking.InboxArtifactRef{{ID: plan.ID, Version: 1}}) ||
		seen.Created.Title != "Found by the run" || seen.Created.ID == task.ID ||
		seen.Moved.Audit.Actor != "inspect" || seen.Moved.Audit.Summary != "Still working." || seen.Moved.Task.Status != tracking.StatusRunning {
		t.Fatalf("writes of the run: %+v", seen)
	}

	// With a configuration that names Todoist the run's credential gets the
	// refusal of the commands from every tool, and from the command.
	if len(seen.Guarded) != 7 || !strings.HasPrefix(seen.GuardedCommand, `1 {"error":{"code":"unsupported_backend","message":"`+backendError.Message+`"}}`) {
		t.Fatalf("guarded tools %v, guarded command %q", seen.Guarded, seen.GuardedCommand)
	}
	for tool, message := range seen.Guarded {
		if message != backendError.Message {
			t.Fatalf("%s under the guard said %q", tool, message)
		}
	}
	// Another pull request than the card's is refused by the server's own
	// rule, the same as in a session, and says whose action a change is.
	var relinked observedFailure
	if refusal, found := strings.CutPrefix(seen.Relinked, "true "); !found || json.Unmarshal([]byte(refusal), &relinked) != nil ||
		relinked.Error != "pull_request_already_linked" || !strings.Contains(relinked.Message, "already links another pull request") ||
		!strings.Contains(relinked.Next, "the user") || !strings.Contains(relinked.Next, "inbox_create") {
		t.Fatalf("another link in the run = %s", seen.Relinked)
	}

	// The report through the tool ends the run as a CLI report does.
	report := string(waitFor("report", 30*time.Second))
	failed, text, _ := strings.Cut(report, "\n")
	var receipt tracking.CardReceipt
	if failed != "false" || json.Unmarshal([]byte(text), &receipt) != nil || receipt.Audit.RunID != runID || receipt.Audit.Actor != "inspect" ||
		receipt.Audit.Kind != tracking.CardReported || receipt.Audit.Summary != "Reported through MCP." || receipt.Audit.ReportedStatus != tracking.StatusComplete {
		t.Fatalf("report = %s", report)
	}
	done := waitCLITask(t, f, registered.Owner, task.ID, tracking.StatusComplete, 15*time.Second)
	if done.Phase != "done" || done.PRURL != seen.Linked.PRURL || done.Title != task.Title {
		t.Fatalf("card after the run: %+v", done)
	}
	if untouched := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(other.ID)); untouched.Revision != other.Revision {
		t.Fatalf("another card changed: %+v", untouched)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		status := taskRuns(t, f, registered.Owner, task.ID)
		if detail, known := status.CandidateDetails[runID]; !known || detail.State != tracking.DaemonRunRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the reported run never ended: %+v", status)
		}
	}
}

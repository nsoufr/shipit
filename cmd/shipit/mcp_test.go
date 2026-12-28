package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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

// mcpPeer is a synthetic MCP client on the standard streams of a server
// process, as a harness is.
type mcpPeer struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string
	stderr *bytes.Buffer
	id     int
}

func startMCP(t *testing.T, cmd *exec.Cmd) *mcpPeer {
	t.Helper()
	p := &mcpPeer{t: t, cmd: cmd, lines: make(chan string, 16), stderr: &bytes.Buffer{}}
	var err error
	p.stdin, err = cmd.StdinPipe()
	sessionOK(t, err)
	stdout, err := cmd.StdoutPipe()
	sessionOK(t, err)
	cmd.Stderr = p.stderr
	sessionOK(t, cmd.Start())
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(nil, 8<<20)
		for scanner.Scan() {
			p.lines <- scanner.Text()
		}
		close(p.lines)
	}()
	t.Cleanup(func() {
		_ = p.stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return p
}

type mcpReply struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// request sends one request and returns its answer.
func (p *mcpPeer) request(method string, params any) mcpReply {
	p.t.Helper()
	p.id++
	message := map[string]any{"jsonrpc": "2.0", "id": p.id, "method": method}
	if params != nil {
		message["params"] = params
	}
	frame, err := json.Marshal(message)
	sessionOK(p.t, err)
	if _, err := p.stdin.Write(append(frame, '\n')); err != nil {
		p.t.Fatalf("send %s: %v (stderr %q)", method, err, p.stderr.String())
	}
	select {
	case line, open := <-p.lines:
		var reply mcpReply
		if !open || json.Unmarshal([]byte(line), &reply) != nil || string(reply.ID) != fmt.Sprint(p.id) {
			p.t.Fatalf("answer to %s: %q, open %v (stderr %q)", method, line, open, p.stderr.String())
		}
		return reply
	case <-time.After(20 * time.Second):
		p.t.Fatalf("no answer to %s", method)
	}
	return mcpReply{}
}

// call calls a tool and returns its text and whether it failed.
func (p *mcpPeer) call(tool string, arguments any) (string, bool) {
	p.t.Helper()
	reply := p.request("tools/call", map[string]any{"name": tool, "arguments": arguments})
	var result struct {
		Content []struct{ Type, Text string }
		IsError *bool `json:"isError"`
	}
	if reply.Error != nil || json.Unmarshal(reply.Result, &result) != nil || len(result.Content) != 1 ||
		result.Content[0].Type != "text" || result.IsError == nil {
		p.t.Fatalf("%s answered %s, error %+v", tool, reply.Result, reply.Error)
	}
	return result.Content[0].Text, *result.IsError
}

// ok calls a tool that must succeed and decodes its text.
func mcpOK[T any](p *mcpPeer, tool string, arguments any) T {
	p.t.Helper()
	text, failed := p.call(tool, arguments)
	var value T
	if failed || json.Unmarshal([]byte(text), &value) != nil {
		p.t.Fatalf("%s failed %v: %s", tool, failed, text)
	}
	return value
}

type observedFailure struct {
	Error    string          `json:"error"`
	Message  string          `json:"message"`
	Next     string          `json:"next"`
	Revision uint64          `json:"revision"`
	Phase    tracking.Phase  `json:"phase"`
	Status   tracking.Status `json:"status"`
	Task     *tracking.Task  `json:"task"`
}

// refused calls a tool that must fail with code.
func (p *mcpPeer) refused(code, tool string, arguments any) observedFailure {
	p.t.Helper()
	text, failed := p.call(tool, arguments)
	var failure observedFailure
	if !failed || json.Unmarshal([]byte(text), &failure) != nil || failure.Error != code || failure.Message == "" || failure.Next == "" {
		p.t.Fatalf("%s failed %v, want %s: %s", tool, failed, code, text)
	}
	return failure
}

// invalid calls a tool with arguments the server must refuse as invalid
// params.
func (p *mcpPeer) invalid(tool string, arguments any) {
	p.t.Helper()
	reply := p.request("tools/call", map[string]any{"name": tool, "arguments": arguments})
	if reply.Error == nil || reply.Error.Code != -32602 || reply.Result != nil {
		p.t.Fatalf("%s with %v answered %s, error %+v", tool, arguments, reply.Result, reply.Error)
	}
}

// end closes the server's input and returns how it exited.
func (p *mcpPeer) end() cliResult {
	p.t.Helper()
	sessionOK(p.t, p.stdin.Close())
	return p.wait()
}

func (p *mcpPeer) wait() cliResult {
	p.t.Helper()
	var rest []string
	deadline := time.After(20 * time.Second)
	for open := true; open; {
		select {
		case line, more := <-p.lines:
			if open = more; more {
				rest = append(rest, line)
			}
		case <-deadline:
			p.t.Fatal("the server did not end")
		}
	}
	err := p.cmd.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		p.t.Fatal(err)
	}
	return cliResult{code: p.cmd.ProcessState.ExitCode(), out: strings.Join(rest, "\n"), errOut: p.stderr.String()}
}

func mcpArgs(scope, owner string, task tracking.TaskID, actor string) []string {
	return []string{"mcp", "--scope", scope, "--project-id", owner, "--task-id", string(task), "--actor", actor}
}

func TestMCPCommandCLI(t *testing.T) {
	f := newCLIFixture(t)
	owner, task := strings.Repeat("a", 64), tracking.TaskID(strings.Repeat("1", 32))
	if got := f.call(t, "mcp", "--help"); got.code != 0 || got.errOut != "" || !strings.HasPrefix(got.out, "Usage: shipit [global options] mcp --scope run|session --project-id ID --task-id ID --actor NAME\n") {
		t.Fatalf("help = %+v", got)
	}
	if got := f.call(t, "help"); !strings.Contains(got.out, "\n  mcp          Serve card tools to one harness session over MCP\n") {
		t.Fatalf("root help does not list the command: %q", got.out)
	}
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}` + "\n"
	for name, args := range map[string][]string{
		"no arguments":   {"mcp"},
		"no scope":       mcpArgs("session", owner, task, "fixture")[3:],
		"other scope":    mcpArgs("card", owner, task, "fixture"),
		"empty scope":    mcpArgs("", owner, task, "fixture"),
		"invalid owner":  mcpArgs("session", "short", task, "fixture"),
		"invalid task":   mcpArgs("session", owner, "short", "fixture"),
		"blank actor":    mcpArgs("session", owner, task, " "),
		"no actor":       mcpArgs("session", owner, task, "fixture")[:7],
		"operand":        append(mcpArgs("session", owner, task, "fixture"), "extra"),
		"repeated scope": append(mcpArgs("session", owner, task, "fixture"), "--scope", "run"),
		"unknown option": append(mcpArgs("session", owner, task, "fixture"), "--run-id", "run_1"),
		"a file path":    append(mcpArgs("session", owner, task, "fixture"), "--input", "/etc/hosts"),
	} {
		cmd := f.command(t, args...)
		cmd.Stdin = strings.NewReader(initialize)
		if got := runCommand(t, cmd); got.code != 2 || got.out != "" || got.errOut != "shipit: Invalid arguments. Run shipit help or use --help on the command.\n" {
			t.Errorf("%s = %+v", name, got)
		}
	}

	// The server of a run answers nothing without the run's credential.
	for _, credential := range []string{"", daemon.FlowLeaseEnv + "="} {
		cmd := f.command(t, mcpArgs("run", owner, task, "fixture")...)
		cmd.Env = append(slices.DeleteFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, daemon.FlowLeaseEnv+"=") }), "UNRELATED=1")
		if credential != "" {
			cmd.Env = append(cmd.Env, credential)
		}
		cmd.Stdin = strings.NewReader(initialize)
		got := runCommand(t, cmd)
		if got.code != 4 || got.out != "" || !strings.HasPrefix(got.errOut, "shipit: shipit mcp --scope run needs the run's credential in SHIPIT_FLOW_CREDENTIAL") {
			t.Fatalf("run scope without a credential (%q) = %+v", credential, got)
		}
	}
	cmd := f.command(t, append([]string{"--json"}, mcpArgs("run", owner, task, "fixture")...)...)
	cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, daemon.FlowLeaseEnv+"=") })
	jsonError(t, runCommand(t, cmd), 4, "mcp_credential")
	jsonError(t, f.call(t, append([]string{"--json", "--runtime-dir", "relative"}, mcpArgs("session", owner, task, "fixture")...)...), 1, "unsafe_path")

	// Without a daemon the server still speaks the protocol and says so
	// in each tool result. It ends with its input.
	server := startMCP(t, f.command(t, mcpArgs("session", owner, task, "fixture")...))
	var initialized struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct{ Name, Version string }
	}
	reply := server.request("initialize", map[string]any{"protocolVersion": "2024-11-05"})
	if reply.Error != nil || json.Unmarshal(reply.Result, &initialized) != nil || initialized.ProtocolVersion != "2024-11-05" ||
		initialized.ServerInfo.Name != "shipit" || initialized.ServerInfo.Version != version {
		t.Fatalf("initialize = %s, %+v", reply.Result, reply.Error)
	}
	if failure := server.refused("unavailable", "task_get", map[string]any{}); !strings.Contains(failure.Next, "daemon is not answering") {
		t.Fatalf("no daemon: %+v", failure)
	}
	if got := server.end(); got.code != 0 || got.out != "" || got.errOut != "" {
		t.Fatalf("end of input = %+v", got)
	}
}

func TestMCPToolListCLI(t *testing.T) {
	f := newCLIFixture(t)
	server := startMCP(t, f.command(t, mcpArgs("session", strings.Repeat("a", 64), tracking.TaskID(strings.Repeat("1", 32)), "fixture")...))
	// Codex probes before it initializes.
	if reply := server.request("server/discover", map[string]any{}); reply.Error == nil || reply.Error.Code != -32601 {
		t.Fatalf("probe = %s, %+v", reply.Result, reply.Error)
	}
	var listed struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Type                 string                     `json:"type"`
				Properties           map[string]json.RawMessage `json:"properties"`
				Required             []string                   `json:"required"`
				AdditionalProperties *bool                      `json:"additionalProperties"`
			} `json:"inputSchema"`
			Annotations *struct {
				ReadOnlyHint bool `json:"readOnlyHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	reply := server.request("tools/list", nil)
	if reply.Error != nil || json.Unmarshal(reply.Result, &listed) != nil {
		t.Fatalf("tools/list = %s, %+v", reply.Result, reply.Error)
	}
	inputs := map[string][]string{
		"task_get": nil, "task_report": {"revision", "status", "summary", "to_phase", "to_status"},
		"task_move": {"phase", "revision", "status", "summary"}, "task_link_pr": {"pr_url", "revision"},
		"task_create":  {"labels", "original_report", "phase", "pr_url", "priority", "title"},
		"inbox_create": {"action_hint", "artifacts", "kind", "message"}, "artifact_list": {"cursor", "limit"},
		"artifact_versions": {"artifact_id", "cursor", "limit"}, "artifact_read": {"artifact_id", "version"},
		"decision_list": {"cursor", "limit"}, "comment_list": {"cursor", "limit"},
	}
	required := map[string][]string{"task_report": {"revision", "status", "summary"}, "task_move": {"revision", "phase", "status"},
		"task_link_pr": {"revision", "pr_url"}, "task_create": {"title"}, "inbox_create": {"kind", "message"},
		"artifact_versions": {"artifact_id"}, "artifact_read": {"artifact_id", "version"}}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		var properties []string
		for property := range tool.InputSchema.Properties {
			properties = append(properties, property)
		}
		slices.Sort(properties)
		readOnly := !slices.Contains([]string{"task_report", "task_move", "task_link_pr", "task_create", "inbox_create"}, tool.Name)
		if !slices.Equal(properties, inputs[tool.Name]) || !slices.Equal(tool.InputSchema.Required, required[tool.Name]) ||
			tool.InputSchema.Type != "object" || tool.InputSchema.AdditionalProperties == nil || *tool.InputSchema.AdditionalProperties ||
			tool.Description == "" || (tool.Annotations != nil && tool.Annotations.ReadOnlyHint) != readOnly {
			t.Errorf("tool %s: properties %q, required %q, annotations %+v, schema %+v", tool.Name, properties, tool.InputSchema.Required, tool.Annotations, tool.InputSchema)
		}
		// Nothing the server fixed can be named by the model.
		for _, fixed := range []string{"project", "project_id", "task", "task_id", "actor", "run", "run_id", "path", "file", "input", "output"} {
			if _, offered := tool.InputSchema.Properties[fixed]; offered {
				t.Errorf("tool %s takes %s", tool.Name, fixed)
			}
		}
	}
	if !slices.Equal(names, mcp.CardTools()) || len(names) != 11 {
		t.Fatalf("tools = %q, want %q", names, mcp.CardTools())
	}
	if reply := server.request("ping", nil); reply.Error != nil || string(reply.Result) != "{}" {
		t.Fatalf("ping = %s, %+v", reply.Result, reply.Error)
	}
	if got := server.end(); got.code != 0 || got.out != "" || got.errOut != "" {
		t.Fatalf("end of input = %+v", got)
	}
}

func TestMCPSessionToolsCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("b", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Project")
	card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Session card",
		"--original-report", "As reported", "--priority", "2", "--label", "keep", "--label", "also")
	other := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Other card")
	card = successJSON[tracking.Task](t, f, "task", "update", "--project-id", owner, "--task-id", string(card.ID), "--revision", "1", "--description", "Described")
	attach := func(title, body string) tracking.ArtifactVersion {
		t.Helper()
		path := filepath.Join(f.root, "artifact body")
		sessionOK(t, os.WriteFile(path, []byte(body), 0600))
		return successJSON[tracking.ArtifactVersion](t, f, "task", "artifact", "create", "--project-id", owner, "--task-id", string(card.ID),
			"--title", title, "--input", path)
	}
	plan := attach("Plan", "Step one\nStep \"two\" \u00e9\n")
	path := filepath.Join(f.root, "artifact body")
	sessionOK(t, os.WriteFile(path, []byte("Step one, revised\n"), 0600))
	revised := successJSON[tracking.ArtifactVersion](t, f, "task", "artifact", "append", "--project-id", owner, "--task-id", string(card.ID),
		"--artifact-id", string(plan.ID), "--title", "Plan", "--input", path)
	binary := attach("Binary", "PK\x03\x04\xff\xfe")
	atLimit := attach("At the limit", strings.Repeat("a", 256<<10))
	overLimit := attach("Over the limit", strings.Repeat("a", 256<<10+1))
	comment := successJSON[tracking.Comment](t, f, "task", "comment", "add", "--project-id", owner, "--task-id", string(card.ID), "--body", "A comment")

	// A session's server sends no credential, whatever its environment
	// holds: the daemon would refuse this one.
	cmd := f.command(t, mcpArgs("session", owner, card.ID, "shape")...)
	cmd.Env = append(cmd.Env, daemon.FlowLeaseEnv+"=not-a-credential-the-daemon-issued")
	server := startMCP(t, cmd)
	server.request("initialize", map[string]any{"protocolVersion": "2025-06-18"})

	read := mcpOK[tracking.Task](server, "task_get", map[string]any{})
	if read.ID != card.ID || read.Title != "Session card" || read.Description != "Described" || read.Revision != 2 || read.Phase != "backlog" || read.Status != "queued" {
		t.Fatalf("task_get = %+v", read)
	}
	artifacts := mcpOK[tracking.Page[tracking.ArtifactVersion]](server, "artifact_list", map[string]any{"limit": 2})
	if len(artifacts.Items) != 2 || artifacts.NextCursor == "" {
		t.Fatalf("first artifact page = %+v", artifacts)
	}
	rest := mcpOK[tracking.Page[tracking.ArtifactVersion]](server, "artifact_list", map[string]any{"cursor": artifacts.NextCursor})
	var listed []tracking.ArtifactID
	for _, item := range append(artifacts.Items, rest.Items...) {
		listed = append(listed, item.ID)
	}
	wanted := []tracking.ArtifactID{plan.ID, binary.ID, atLimit.ID, overLimit.ID}
	slices.Sort(wanted)
	if !slices.Equal(listed, wanted) || rest.NextCursor != "" {
		t.Fatalf("artifacts = %q, want %q", listed, wanted)
	}
	versions := mcpOK[tracking.Page[tracking.ArtifactVersion]](server, "artifact_versions", map[string]any{"artifact_id": plan.ID})
	if len(versions.Items) != 2 || versions.Items[0].Version != 1 || versions.Items[1].SHA256 != revised.SHA256 {
		t.Fatalf("artifact_versions = %+v", versions)
	}
	type readArtifact struct {
		Artifact tracking.ArtifactVersion `json:"artifact"`
		Body     *string                  `json:"body"`
	}
	first := mcpOK[readArtifact](server, "artifact_read", map[string]any{"artifact_id": plan.ID, "version": 1})
	if first.Body == nil || *first.Body != "Step one\nStep \"two\" \u00e9\n" || first.Artifact.SHA256 != plan.SHA256 || first.Artifact.Title != "Plan" || first.Artifact.Version != 1 {
		t.Fatalf("artifact_read = %+v", first)
	}
	if second := mcpOK[readArtifact](server, "artifact_read", map[string]any{"artifact_id": plan.ID, "version": 2}); *second.Body != "Step one, revised\n" {
		t.Fatalf("artifact_read of version 2 = %+v", second)
	}
	if whole := mcpOK[readArtifact](server, "artifact_read", map[string]any{"artifact_id": atLimit.ID, "version": 1}); len(*whole.Body) != 256<<10 {
		t.Fatalf("a body at the limit has %d bytes", len(*whole.Body))
	}
	for code, id := range map[string]tracking.ArtifactID{"artifact_too_large_to_read": overLimit.ID, "artifact_not_text": binary.ID} {
		text, _ := server.call("artifact_read", map[string]any{"artifact_id": id, "version": 1})
		if failure := server.refused(code, "artifact_read", map[string]any{"artifact_id": id, "version": 1}); failure.Task != nil || strings.Contains(text, "aaaa") || strings.Contains(text, "PK") {
			t.Fatalf("%s returned content: %.200s", code, text)
		}
	}
	server.refused("not_found", "artifact_read", map[string]any{"artifact_id": strings.Repeat("0", 32), "version": 1})
	server.refused("not_found", "artifact_read", map[string]any{"artifact_id": plan.ID, "version": 9})
	server.refused("invalid_input", "artifact_versions", map[string]any{"artifact_id": "no such id"})
	server.invalid("artifact_list", map[string]any{"limit": 101})
	comments := mcpOK[tracking.Page[tracking.Comment]](server, "comment_list", map[string]any{})
	if len(comments.Items) != 1 || comments.Items[0].ID != comment.ID || comments.Items[0].Body != "A comment" {
		t.Fatalf("comment_list = %+v", comments)
	}
	if decisions := mcpOK[tracking.Page[tracking.HumanDecision]](server, "decision_list", map[string]any{"limit": 5}); len(decisions.Items) != 0 {
		t.Fatalf("decision_list = %+v", decisions)
	}

	// Arguments the schema does not allow never reach the daemon.
	for tool, arguments := range map[string][]map[string]any{
		"task_get":          {{"task_id": other.ID}, {"project_id": owner}},
		"task_report":       {{"status": "running", "summary": "x"}, {"revision": 2, "summary": "x"}, {"revision": 2, "status": "running"}, {"revision": "2", "status": "running", "summary": "x"}, {"revision": 2, "status": "running", "summary": "x", "run_id": "run_1"}, {"revision": 2, "status": "running", "summary": "x", "actor": "someone"}, {"revision": -1, "status": "running", "summary": "x"}},
		"task_move":         {{"revision": 2, "phase": "build"}, {"revision": 2, "status": "queued"}, {"phase": "build", "status": "queued"}, {"revision": 2, "phase": "build", "status": "queued", "task_id": other.ID}},
		"task_link_pr":      {{"revision": 2}, {"pr_url": "https://github.com/example/widgets/pull/7"}, {"revision": 2, "pr_url": ""}, {"revision": 2, "pr_url": "https://github.com/example/widgets/pull/7", "title": "Renamed"}},
		"task_create":       {{}, {"title": ""}, {"title": "x", "priority": 300}, {"title": "x", "labels": "one"}, {"title": "x", "project_id": owner}},
		"inbox_create":      {{"kind": "notification"}, {"message": "x"}, {"kind": "notification", "message": "x", "task_id": other.ID}, {"kind": "notification", "message": "x", "artifacts": []map[string]any{{"id": plan.ID, "version": 1, "path": "/etc/hosts"}}}, {"kind": "notification", "message": "x", "source": "human"}},
		"artifact_list":     {{"limit": "2"}, {"task_id": other.ID}},
		"artifact_versions": {{}, {"artifact_id": ""}},
		"artifact_read":     {{"artifact_id": plan.ID}, {"version": 1}, {"artifact_id": plan.ID, "version": 1, "output": "/tmp/x"}},
		"decision_list":     {{"cursor": 7}},
		"comment_list":      {{"comment_id": comment.ID}},
	} {
		for _, each := range arguments {
			server.invalid(tool, each)
		}
	}

	// The link is all task_link_pr changes.
	const pr = "https://github.com/example/widgets/pull/7"
	stale := server.refused("conflict", "task_link_pr", map[string]any{"revision": 1, "pr_url": pr})
	if stale.Revision != 2 || stale.Phase != "backlog" || stale.Status != "queued" || stale.Task != nil {
		t.Fatalf("stale link = %+v", stale)
	}
	server.refused("invalid_input", "task_link_pr", map[string]any{"revision": 2, "pr_url": "not a link"})
	linked := mcpOK[tracking.Task](server, "task_link_pr", map[string]any{"revision": 2, "pr_url": pr})
	if linked.PRURL != pr || linked.Revision != 3 || linked.Title != "Session card" || linked.Description != "Described" ||
		linked.Priority != tracking.P2 || !slices.Equal(linked.Labels, []string{"keep", "also"}) || linked.OriginalReport != "As reported" {
		t.Fatalf("task_link_pr = %+v", linked)
	}
	// Any other link is refused once the card has one, whatever it is.
	server.refused("pull_request_already_linked", "task_link_pr", map[string]any{"revision": 3, "pr_url": "not a link"})

	// A report and a move are recorded under the session's actor.
	conflict := server.refused("conflict", "task_report", map[string]any{"revision": 2, "status": "running", "summary": "Stale"})
	if conflict.Revision != 3 || conflict.Phase != "backlog" || conflict.Status != "queued" {
		t.Fatalf("stale report = %+v", conflict)
	}
	server.refused("invalid_input", "task_report", map[string]any{"revision": 3, "status": "no such status", "summary": "x"})
	server.refused("invalid_input", "task_report", map[string]any{"revision": 3, "status": "running", "summary": "x", "to_status": "queued"})
	reported := mcpOK[tracking.CardReceipt](server, "task_report", map[string]any{"revision": 3, "status": "complete", "summary": "Shaped.", "to_phase": "shaping", "to_status": "waiting_for_user"})
	if reported.Task.Revision != 4 || reported.Task.Phase != "shaping" || reported.Task.Status != "waiting_for_user" || reported.Audit.Actor != "shape" ||
		reported.Audit.Summary != "Shaped." || reported.Audit.ReportedStatus != "complete" || reported.Audit.RunID != "" || reported.Audit.Kind != tracking.CardReported {
		t.Fatalf("task_report = %+v", reported)
	}
	if moved := server.refused("conflict", "task_move", map[string]any{"revision": 3, "phase": "build", "status": "queued"}); moved.Revision != 4 || moved.Phase != "shaping" {
		t.Fatalf("stale move = %+v", moved)
	}
	server.refused("invalid_input", "task_move", map[string]any{"revision": 4, "phase": "no such phase", "status": "queued"})
	moved := mcpOK[tracking.CardReceipt](server, "task_move", map[string]any{"revision": 4, "phase": "build", "status": "queued", "summary": "Ready to build."})
	if moved.Task.Revision != 5 || moved.Task.Phase != "build" || moved.Task.Status != "queued" || moved.Audit.Actor != "shape" ||
		moved.Audit.Summary != "Ready to build." || moved.Audit.Kind != tracking.CardMoved {
		t.Fatalf("task_move = %+v", moved)
	}
	if quiet := mcpOK[tracking.CardReceipt](server, "task_move", map[string]any{"revision": 5, "phase": "build", "status": "blocked"}); quiet.Audit.Summary != "" || quiet.Task.Status != "blocked" {
		t.Fatalf("task_move without a summary = %+v", quiet)
	}

	made := mcpOK[tracking.Task](server, "task_create", map[string]any{"title": "Follow-up", "original_report": "Found while shaping", "phase": "shaping",
		"priority": 1, "labels": []string{"follow-up"}, "pr_url": "https://github.com/example/widgets/pull/8"})
	if made.ID == card.ID || made.ProjectID != card.ProjectID || made.Title != "Follow-up" || made.OriginalReport != "Found while shaping" || made.Phase != "shaping" ||
		made.Priority != tracking.P1 || !slices.Equal(made.Labels, []string{"follow-up"}) || made.PRURL != "https://github.com/example/widgets/pull/8" {
		t.Fatalf("task_create = %+v", made)
	}
	if plain := mcpOK[tracking.Task](server, "task_create", map[string]any{"title": "Plain"}); plain.Phase != "backlog" || plain.Title != "Plain" {
		t.Fatalf("task_create with a title only = %+v", plain)
	}
	server.refused("invalid_input", "task_create", map[string]any{"title": "x", "phase": "no such phase"})
	server.invalid("task_create", map[string]any{"title": "x", "priority": 9})

	entry := mcpOK[tracking.InboxEntry](server, "inbox_create", map[string]any{"kind": "findings", "message": "Two findings.", "action_hint": "Review them.",
		"artifacts": []map[string]any{{"id": plan.ID, "version": 2}}})
	if entry.TaskID != card.ID || entry.Kind != tracking.InboxFindings || entry.Message != "Two findings." || entry.ActionHint != "Review them." ||
		entry.Provenance != (tracking.Provenance{Source: tracking.SourceHarness, Author: "shape"}) ||
		!slices.Equal(entry.Artifacts, []tracking.InboxArtifactRef{{ID: plan.ID, Version: 2}}) {
		t.Fatalf("inbox_create = %+v", entry)
	}
	if bare := mcpOK[tracking.InboxEntry](server, "inbox_create", map[string]any{"kind": "notification", "message": "Done."}); bare.TaskID != card.ID || len(bare.Artifacts) != 0 {
		t.Fatalf("inbox_create without options = %+v", bare)
	}
	server.invalid("inbox_create", map[string]any{"kind": "no such kind", "message": "x"})
	server.refused("not_found", "inbox_create", map[string]any{"kind": "notification", "message": "x", "artifacts": []map[string]any{{"id": strings.Repeat("0", 32), "version": 1}}})

	if got := server.end(); got.code != 0 || got.out != "" || got.errOut != "" {
		t.Fatalf("end of input = %+v", got)
	}
	// What the CLI reads is what the tools wrote, and nothing else changed.
	final := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(card.ID))
	if final.Revision != 6 || final.Phase != "build" || final.Status != "blocked" || final.PRURL != pr || final.Title != "Session card" {
		t.Fatalf("card after the session = %+v", final)
	}
	if untouched := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(other.ID)); untouched.Revision != other.Revision {
		t.Fatalf("another card changed: %+v", untouched)
	}
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--project-id", owner)
	if len(inbox.Items) != 2 {
		t.Fatalf("inbox = %+v", inbox)
	}
	if cards := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", owner); len(cards.Items) != 4 {
		t.Fatalf("cards = %d", len(cards.Items))
	}
}

// A write whose answer is lost is never sent again: the server reads the
// card instead, or says that a created item may exist.
func TestMCPWriteOutcomesCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("c", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Project")
	card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Card")
	step := func(method string, answer bool) func(*net.UnixConn, requestFrame) error {
		return func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != method {
				return fmt.Errorf("expected %s, got %s", method, req.Method)
			}
			if strings.Contains(string(req.raw), `"credential"`) {
				return fmt.Errorf("a session sent a credential: %s", req.raw)
			}
			frame, err := forwardFrame(f.run, req)
			if err != nil || !answer {
				return err
			}
			return replyFrame(conn, frame)
		}
	}
	const pr = "https://github.com/example/widgets/pull/9"
	for _, tc := range []struct {
		name      string
		steps     []func(*net.UnixConn, requestFrame) error
		tool      string
		arguments map[string]any
		code      string
		check     func(*testing.T, observedFailure)
	}{
		{"lost report", []func(*net.UnixConn, requestFrame) error{step("task.report", false), step("task.get", true)},
			"task_report", map[string]any{"revision": 1, "status": "running", "summary": "Started."}, "uncertain_write",
			func(t *testing.T, got observedFailure) {
				if got.Task == nil || got.Task.Revision != 2 || got.Task.Status != "running" || !strings.Contains(got.Next, "do not send the call again unless") {
					t.Fatalf("lost report = %+v", got)
				}
			}},
		{"lost move", []func(*net.UnixConn, requestFrame) error{step("task.move", false), step("task.get", true)},
			"task_move", map[string]any{"revision": 2, "phase": "shaping", "status": "queued"}, "uncertain_write",
			func(t *testing.T, got observedFailure) {
				if got.Task == nil || got.Task.Revision != 3 || got.Task.Phase != "shaping" || got.Revision != 0 {
					t.Fatalf("lost move = %+v", got)
				}
			}},
		{"lost link", []func(*net.UnixConn, requestFrame) error{step("task.get", true), step("task.update", false), step("task.get", true)},
			"task_link_pr", map[string]any{"revision": 3, "pr_url": pr}, "uncertain_write",
			func(t *testing.T, got observedFailure) {
				if got.Task == nil || got.Task.Revision != 4 || got.Task.PRURL != pr {
					t.Fatalf("lost link = %+v", got)
				}
			}},
		{"lost report and lost card", []func(*net.UnixConn, requestFrame) error{step("task.report", false), step("task.get", false)},
			"task_report", map[string]any{"revision": 4, "status": "running", "summary": "Again."}, "uncertain_write",
			func(t *testing.T, got observedFailure) {
				if got.Task != nil || !strings.Contains(got.Next, "Call task_get before anything else") {
					t.Fatalf("lost report and card = %+v", got)
				}
			}},
		{"conflict", []func(*net.UnixConn, requestFrame) error{step("task.move", true), step("task.get", true)},
			"task_move", map[string]any{"revision": 1, "phase": "build", "status": "queued"}, "conflict",
			func(t *testing.T, got observedFailure) {
				if got.Revision != 5 || got.Phase != "shaping" || got.Status != "running" || got.Task != nil {
					t.Fatalf("conflict = %+v", got)
				}
			}},
		{"conflict and lost card", []func(*net.UnixConn, requestFrame) error{step("task.move", true), step("task.get", false)},
			"task_move", map[string]any{"revision": 1, "phase": "build", "status": "queued"}, "conflict",
			func(t *testing.T, got observedFailure) {
				if got.Revision != 0 || got.Phase != "" || !strings.Contains(got.Next, "Call task_get before anything else") {
					t.Fatalf("conflict and lost card = %+v", got)
				}
			}},
		{"link whose card cannot be read", []func(*net.UnixConn, requestFrame) error{step("task.get", false)},
			"task_link_pr", map[string]any{"revision": 5, "pr_url": pr}, "unavailable", func(*testing.T, observedFailure) {}},
		{"another link", []func(*net.UnixConn, requestFrame) error{step("task.get", true)},
			"task_link_pr", map[string]any{"revision": 5, "pr_url": "https://example.invalid/pull/1"}, "pull_request_already_linked", func(*testing.T, observedFailure) {}},
		{"lost create", []func(*net.UnixConn, requestFrame) error{step("task.create", false)},
			"task_create", map[string]any{"title": "Maybe created"}, "uncertain_write",
			func(t *testing.T, got observedFailure) {
				if got.Next != "The item may exist. Do not send this call again." || got.Task != nil {
					t.Fatalf("lost create = %+v", got)
				}
			}},
		{"lost inbox entry", []func(*net.UnixConn, requestFrame) error{step("inbox.create", false)},
			"inbox_create", map[string]any{"kind": "notification", "message": "Maybe created"}, "uncertain_write",
			func(t *testing.T, got observedFailure) {
				if got.Next != "The item may exist. Do not send this call again." {
					t.Fatalf("lost inbox entry = %+v", got)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, listener := f.withPeer(t, strings.ReplaceAll(tc.name, " ", "-"))
			await := servePeer(t, listener, tc.steps...)
			server := startMCP(t, proxy.command(t, mcpArgs("session", owner, card.ID, "fixture")...))
			tc.check(t, server.refused(tc.code, tc.tool, tc.arguments))
			// Nothing was sent a second time.
			await()
			if got := server.end(); got.code != 0 || got.errOut != "" {
				t.Fatalf("end of input = %+v", got)
			}
		})
	}
	// Every lost write was applied exactly once.
	final := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(card.ID))
	if final.Revision != 5 || final.PRURL != pr {
		t.Fatalf("card = %+v", final)
	}
	cards := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", owner)
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--project-id", owner)
	if len(cards.Items) != 2 || len(inbox.Items) != 1 {
		t.Fatalf("%d cards and %d inbox entries", len(cards.Items), len(inbox.Items))
	}
}

func TestMCPEndsWithItsHarnessCLI(t *testing.T) {
	f := newCLIFixture(t)
	owner, task := strings.Repeat("a", 64), tracking.TaskID(strings.Repeat("1", 32))
	// Claude Code interrupts its servers at exit; Codex closes their input.
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		server := startMCP(t, f.command(t, mcpArgs("session", owner, task, "fixture")...))
		server.request("ping", nil)
		started := time.Now()
		sessionOK(t, server.cmd.Process.Signal(signal))
		got := server.wait()
		if got.code != 130 || got.out != "" || got.errOut != "shipit: The command was interrupted.\n" || time.Since(started) > 5*time.Second {
			t.Fatalf("%v = %+v after %v", signal, got, time.Since(started))
		}
	}
}

type mcpBrokenOutput struct{}

func (mcpBrokenOutput) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func TestMCPServerInProcess(t *testing.T) {
	owner, task := strings.Repeat("a", 64), tracking.TaskID(strings.Repeat("1", 32))
	input := mcpInput
	defer func() { mcpInput = input }()
	runtime := t.TempDir()
	args := append([]string{"--runtime-dir", runtime, "--config-dir", t.TempDir(), "--data-dir", t.TempDir()}, mcpArgs("session", owner, task, "fixture")...)

	// The requests come from the seam and the answers go to standard
	// output alone.
	mcpInput = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n" + `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	var stdout, stderr bytes.Buffer
	t.Setenv(daemon.FlowLeaseEnv, "from the shell")
	if code := run(t.Context(), args, &stdout, &stderr); code != 0 || stdout.String() != `{"jsonrpc":"2.0","id":1,"result":{}}`+"\n" || stderr.Len() != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	if value, set := os.LookupEnv(daemon.FlowLeaseEnv); set {
		t.Fatalf("a session's server kept the credential %q", value)
	}

	// A harness that closed the server's output ends it with a failure.
	mcpInput = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")
	stderr.Reset()
	if code := run(t.Context(), args, mcpBrokenOutput{}, &stderr); code != 1 || stderr.String() != "shipit: The Shipit operation failed.\n" {
		t.Fatalf("broken output: exit %d, stderr %q", code, stderr.String())
	}

	// A run's server keeps the credential for the daemon's client.
	t.Setenv(daemon.FlowLeaseEnv, "run credential")
	mcpInput = strings.NewReader("")
	stderr.Reset()
	args[len(args)-7] = "run"
	if code := run(t.Context(), args, &stdout, &stderr); code != 0 || stderr.Len() != 0 || os.Getenv(daemon.FlowLeaseEnv) != "run credential" {
		t.Fatalf("run scope: exit %d, stderr %q", code, stderr.String())
	}

	// A canceled server ends although its input stays open.
	reader, writer := io.Pipe()
	defer writer.Close()
	mcpInput = reader
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stderr.Reset()
	if code := run(ctx, args, &stdout, &stderr); code != 130 {
		t.Fatalf("canceled: exit %d, stderr %q", code, stderr.String())
	}
}

func TestMCPResults(t *testing.T) {
	if got := mcpAnswer(make(chan int), nil); !got.IsError || !strings.Contains(got.Text, `"error":"internal_error"`) {
		t.Fatalf("unencodable result = %+v", got)
	}
	if got := mcpAnswer(struct {
		Name string `json:"name"`
	}{"x"}, nil); got.IsError || got.Text != `{"name":"x"}` {
		t.Fatalf("result = %+v", got)
	}
	for _, tc := range []struct {
		err        error
		code, next string
	}{
		{tracking.ErrConflict, "conflict", "The card changed."},
		{errors.Join(daemon.ErrUncertainWrite, daemon.ErrUnavailable), "uncertain_write", "Call task_get before anything else"},
		{daemon.ErrFlowCredential, "flow_credential_denied", "This run's credential does not allow the call."},
		{daemon.ErrUnavailable, "unavailable", "daemon is not answering"},
		{context.Canceled, "canceled", "The server is stopping."},
		{tracking.ErrInvalid, "invalid_input", "Correct the arguments"},
		{tracking.ErrNotFound, "not_found", "Check the identifier"},
		{daemon.ErrResponseTooLarge, "response_too_large", "smaller page"},
		{daemon.ErrProtocol, "protocol_error", "Do not repeat the call unchanged."},
		{errors.New("anything else"), "internal_error", "Do not repeat the call unchanged."},
	} {
		got, want := mcpDescribe(tc.err), diagnose(tc.err)
		if got.Error != tc.code || got.Message != want.Message || !strings.Contains(got.Next, tc.next) {
			t.Errorf("%v = %+v", tc.err, got)
		}
		var decoded observedFailure
		result := mcpRefusal(got)
		if !result.IsError || json.Unmarshal([]byte(result.Text), &decoded) != nil || decoded.Error != tc.code || decoded.Message != want.Message || decoded.Next != got.Next {
			t.Errorf("%v rendered %+v", tc.err, result)
		}
	}
	// A created item's uncertain outcome is told apart from every other failure.
	if got := created(nil, tracking.ErrInvalid); !strings.Contains(got.Text, `"error":"invalid_input"`) || strings.Contains(got.Text, "may exist") {
		t.Fatalf("refused create = %+v", got)
	}

	var body toolArtifact
	if n, err := body.Write(bytes.Repeat([]byte("a"), maxToolArtifact)); n != maxToolArtifact || err != nil {
		t.Fatalf("a body at the limit: %d, %v", n, err)
	}
	if n, err := body.Write([]byte("b")); n != 0 || !errors.Is(err, errToolArtifact) || body.body.Len() != maxToolArtifact {
		t.Fatalf("a body over the limit: %d, %v", n, err)
	}
}

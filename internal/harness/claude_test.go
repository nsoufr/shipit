package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const claudeFixtureHelp = `Usage: claude [options] [command] [prompt]
  --input-format <format>   Input format (choices:
                            "text", "stream-json")
  --output-format <format>  Output format (choices: "text", "json", "stream-json")
  --permission-mode <mode>  Permissions (choices: "acceptEdits", "dontAsk", "plan")
  --permission-prompts <target>
                            Target (choices: "host", "none", default: "host")
  --model <model>           Model for the current session
  --settings <file-or-json> Settings file or JSON string
  -p, --print               Print response and exit
  --verbose                 Verbose output
`

func claudeProbeFixture(t *testing.T, version, help string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude fixture")
	script := "#!/bin/sh\nset -eu\ncase \"$#:$1\" in\n" +
		"1:--version) /bin/cat <<'SHIPIT_VERSION'\n" + version + "\nSHIPIT_VERSION\n;;\n" +
		"1:--help) /bin/cat <<'SHIPIT_HELP'\n" + help + "\nSHIPIT_HELP\n;;\n" +
		"*) exit 19;;\nesac\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudeDiscovery(t *testing.T) {
	ctx := t.Context()
	const banner = "2.1.337 (Claude Code)"
	fixture := claudeProbeFixture(t, banner, claudeFixtureHelp)
	path := filepath.Join(filepath.Dir(fixture), "claude")
	if err := os.Rename(fixture, path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(path)+string(os.PathListSeparator)+os.Getenv("PATH"))
	adapter, err := DiscoverClaude(ctx, "")
	if err != nil || adapter.Version != "2.1.337" {
		t.Fatalf("discover = %q, %v", adapter.Version, err)
	}

	for _, tc := range []struct {
		name, banner, help string
	}{
		{"no print usage", banner, strings.Replace(claudeFixtureHelp, "Usage: claude", "Usage: other", 1)},
		{"missing choices", banner, strings.Replace(claudeFixtureHelp, "(choices:", "(possible values:", 1)},
		{"foreign banner", "2.1.337 (Other CLI)", claudeFixtureHelp},
		{"older version", "2.1.258 (Claude Code)", claudeFixtureHelp},
		{"later major", "3.0.0 (Claude Code)", claudeFixtureHelp},
		{"no stream output", banner, strings.Replace(claudeFixtureHelp, `"text", "json", "stream-json"`, `"text", "json"`, 1)},
		{"unrelated none", banner, strings.Replace(claudeFixtureHelp, `"host", "none", default: "host"`, `"host", default: "host"`, 1) + "  --unrelated <target> (choices: \"none\")\n"},
		{"unrelated choice text", banner, strings.Replace(claudeFixtureHelp, `"acceptEdits", "dontAsk", "plan"`, `"acceptEdits", "plan", default: "dontAsk"`, 1)},
		{"missing settings", banner, strings.Replace(claudeFixtureHelp, "--settings", "--other", 1)},
		{"over stdout limit", banner, claudeFixtureHelp + strings.Repeat("x", 40<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DiscoverClaude(ctx, claudeProbeFixture(t, tc.banner, tc.help))
			if !errors.Is(err, ErrClaudeIncompatible) {
				t.Fatalf("incompatible discovery returned %v", err)
			}
		})
	}

	badProbe := writeCodexTestExecutable(t, t.TempDir(), "claude", "printf 'synthetic probe diagnostic' >&2\nexit 7\n")
	if _, err := DiscoverClaude(ctx, badProbe); !errors.Is(err, ErrClaudeIncompatible) || strings.Contains(err.Error(), "synthetic probe diagnostic") {
		t.Fatalf("failing version probe returned %v", err)
	}

	if _, err := DiscoverClaude(ctx, claudeProbeFixture(t, "garbage\x1b[31m", claudeFixtureHelp)); !errors.Is(err, ErrClaudeIncompatible) ||
		strings.Contains(err.Error(), "garbage") {
		t.Fatalf("unparsable banner returned %v", err)
	}

	badExecutable := filepath.Join(t.TempDir(), "not executable")
	if err := os.WriteFile(badExecutable, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"relative", filepath.Join(t.TempDir(), "missing"), badExecutable} {
		if _, err := DiscoverClaude(ctx, path); !errors.Is(err, ErrClaudeUnavailable) {
			t.Fatalf("unavailable discovery returned %v", err)
		}
	}
}

func TestClaudeDiscoveryAcceptsLaterReleasesOfTheMajor(t *testing.T) {
	ctx := t.Context()
	for _, banner := range []string{"2.1.337 (Claude Code)", "2.1.341 (Claude Code)\n", "2.2.0 (Claude Code)", "2.10.1 (Claude Code)"} {
		c, err := DiscoverClaude(ctx, claudeProbeFixture(t, banner, claudeFixtureHelp))
		if err != nil || c.Version+" (Claude Code)" != strings.TrimSpace(banner) {
			t.Fatalf("discovery of %q = %q, %v", banner, c.Version, err)
		}
	}
	for _, tc := range []struct{ banner, message string }{
		{"2.1.336 (Claude Code)", "found Claude Code 2.1.336, requires 2.x at or after 2.1.337"},
		{"2.0.999 (Claude Code)", "found Claude Code 2.0.999"},
		{"1.9.999 (Claude Code)", "found Claude Code 1.9.999"},
		{"3.0.0 (Claude Code)", "found Claude Code 3.0.0"},
		{"2.1.341 (Other CLI)", "unrecognized"},
		{"2.1 (Claude Code)", "unrecognized"},
		{"2.01.341 (Claude Code)", "unrecognized"},
		{"2.1.3410000000 (Claude Code)", "unrecognized"},
		{"v2.1.341 (Claude Code)", "unrecognized"},
	} {
		c, err := DiscoverClaude(ctx, claudeProbeFixture(t, tc.banner, claudeFixtureHelp))
		if c.Version != "" || !errors.Is(err, ErrClaudeIncompatible) || !strings.Contains(err.Error(), tc.message) {
			t.Fatalf("discovery of %q = %q, %v", tc.banner, c.Version, err)
		}
	}
	// A newer release must still advertise the help capabilities.
	help := strings.Replace(claudeFixtureHelp, "--settings", "--other", 1)
	if _, err := DiscoverClaude(ctx, claudeProbeFixture(t, "2.1.341 (Claude Code)", help)); !errors.Is(err, ErrClaudeIncompatible) {
		t.Fatalf("discovery without required help returned %v", err)
	}
}

func TestClaudeInvocation(t *testing.T) {
	const model = "--synthetic 'preserve' ; $(literal)"
	const prompt = "  Read the worktree.\nQuoted 'value'; $(literal)\n\n"
	const credential = "synthetic credential"
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "unused synthetic native paths"))
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", credential)
	t.Setenv("ANTHROPIC_API_KEY", credential)
	t.Setenv("ANTHROPIC_MODEL", "different")
	t.Setenv("SHIPIT_TEST_UNINHERITED", credential)
	executable := claudeProbeFixture(t, "2.1.337 (Claude Code)", claudeFixtureHelp)
	c, err := DiscoverClaude(t.Context(), executable)
	if err != nil {
		t.Fatal(err)
	}
	req := ClaudeRequest{Model: model, Prompt: prompt, SensitiveValues: []string{credential}, Timeout: time.Second}
	first, err := c.Invocation(req)
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{"--print", "--verbose", "--input-format=text", "--output-format=stream-json",
		"--permission-mode=dontAsk", "--permission-prompts=none", "--model=" + model,
		`--settings={"fallbackModel":[],"switchModelsOnFlag":false}`}
	if first.Adapter != "claude" || first.Executable != executable || first.Stdin != prompt ||
		first.Timeout != req.Timeout || !reflect.DeepEqual(first.Args, wantArgs) ||
		!reflect.DeepEqual(first.SensitiveValues, []string{credential}) || first.Finalize == nil {
		t.Fatalf("wrong invocation layout: %v", first.Args)
	}
	for _, key := range []string{"HOME", "CLAUDE_CONFIG_DIR", "PATH"} {
		if value, ok := os.LookupEnv(key); ok && !slices.Contains(first.Env, key+"="+value) {
			t.Fatalf("native locator %s did not pass", key)
		}
	}
	for _, entry := range first.Env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_MODEL", "SHIPIT_TEST_UNINHERITED", "CODEX_HOME":
			t.Fatalf("unexpected environment entry %s", key)
		}
	}
	first.Env[0] = "OTHER=fixture"
	first.SensitiveValues[0] = "changed"
	req.Model, req.Permission = "", ClaudeAcceptEdits
	second, err := c.Invocation(req)
	if err != nil || second.Args[4] != "--permission-mode=acceptEdits" || len(second.Args) != 6 ||
		slices.Contains(second.Env, "OTHER=fixture") || !reflect.DeepEqual(req.SensitiveValues, []string{credential}) {
		t.Fatalf("wrong explicit permission, default model or input mutation: %v, %v", second.Args, err)
	}
	for _, invalid := range []ClaudeRequest{
		{Prompt: prompt},
		{Prompt: " \n", Timeout: time.Second},
		{Prompt: "x\x00y", Timeout: time.Second},
		{Prompt: "\xff", Timeout: time.Second},
		{Prompt: strings.Repeat("x", MaxStdinBytes+1), Timeout: time.Second},
		{Prompt: prompt, Permission: "bypassPermissions", Timeout: time.Second},
		{Prompt: prompt, Model: "opusplan[1m]", Timeout: time.Second},
		{Prompt: prompt, Model: "bad\x00model", Timeout: time.Second},
	} {
		if _, err := c.Invocation(invalid); !errors.Is(err, ErrClaudeInvocation) {
			t.Fatalf("invalid invocation returned %v", err)
		}
	}
	if _, err := (Claude{}).Invocation(req); !errors.Is(err, ErrClaudeUnavailable) {
		t.Fatalf("zero-value Claude returned %v", err)
	}
}

const claudeSessionA = "3891814a-9740-4acc-a297-4c0b1dd90b3e"
const claudeSessionB = "3891814a-9740-4acc-a297-4c0b1dd90b3f"
const claudeSonnet = "claude-sonnet-5-5"

type claudeFields = map[string]any

func testClaudeLine(t *testing.T, session string, id int, kind, subtype string, fields claudeFields) []byte {
	t.Helper()
	record := claudeFields{"type": kind, "session_id": session, "uuid": fmt.Sprintf("b15f1110-6715-4490-ba42-%012d", id)}
	if subtype != "" {
		record["subtype"] = subtype
	}
	for key, value := range fields {
		record[key] = value
	}
	line, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return line
}

func testClaudeInvocation(t *testing.T, model string) Invocation {
	t.Helper()
	invocation, err := (Claude{path: "/trusted/claude", Version: "2.1.337"}).Invocation(ClaudeRequest{Prompt: "fixture", Model: model, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return invocation
}

func claudeInitFields(model string) claudeFields {
	return claudeFields{"cwd": "/owned/worktree", "model": model, "permissionMode": "dontAsk", "claude_code_version": "2.1.337"}
}

func claudeAssistantFields(model string, parent any) claudeFields {
	return claudeFields{"parent_tool_use_id": parent, "message": claudeFields{
		"type": "message", "role": "assistant", "id": "msg_fixture", "model": model,
		"content": []claudeFields{{"type": "text", "text": "fixture answer"}},
	}}
}

func claudeSuccessFields(index int) claudeFields {
	fields := claudeFields{"is_error": false, "result_index": index, "result": "fixture answer",
		"num_turns": 1, "stop_reason": "end_turn", "terminal_reason": "completed", "permission_denials": []any{}}
	if index != 0 {
		fields["origin"] = claudeFields{"kind": "task-notification"}
	}
	return fields
}

func claudeResultOnly(key string, value any) claudeFields {
	fields := claudeSuccessFields(0)
	fields[key] = value
	return fields
}

func claudeStartupErrorFields() claudeFields {
	return claudeFields{"is_error": true, "num_turns": 0, "result_index": 0, "stop_reason": nil,
		"startup_failure_reason": "org_config_refused", "errors": []string{"fixture failure"}, "permission_denials": []any{}}
}

func claudeRequireProgress(t *testing.T, invocation Invocation, frames ...[]byte) {
	t.Helper()
	for _, frame := range frames {
		if got := invocation.Decode(frame); got.Kind != EventProgress || got.Result != nil {
			t.Fatalf("expected valid progress, got %+v for %s", got, frame)
		}
	}
}

func claudeRequireResult(t *testing.T, invocation Invocation, status ResultStatus, session string) {
	t.Helper()
	got, complete := invocation.Finalize()
	want := &Result{Status: status, Continuation: Continuation{SessionID: session}}
	if !complete || !reflect.DeepEqual(got, want) {
		t.Fatalf("finalize = %+v, %v, want %+v", got, complete, want)
	}
}

func TestClaudeInterleavedDecoders(t *testing.T) {
	left, right := testClaudeInvocation(t, "sonnet[1m]"), testClaudeInvocation(t, "claude-opus-5-5")
	claudeRequireProgress(t, left, testClaudeLine(t, claudeSessionA, 1, "system", "init", claudeInitFields("sonnet")))
	claudeRequireProgress(t, right, testClaudeLine(t, claudeSessionB, 1, "system", "init", claudeInitFields("claude-opus-5-5")))
	claudeRequireProgress(t, left, testClaudeLine(t, claudeSessionA, 2, "assistant", "", claudeAssistantFields(claudeSonnet, nil)))
	claudeRequireProgress(t, right, testClaudeLine(t, claudeSessionB, 2, "assistant", "", claudeAssistantFields("claude-opus-5-5", nil)))
	leftResult := claudeSuccessFields(0)
	leftResult["modelUsage"] = claudeFields{"claude-haiku-5-5": claudeFields{"inputTokens": 1}}
	claudeRequireProgress(t, left, testClaudeLine(t, claudeSessionA, 3, "result", "success", leftResult))
	rightResult := claudeSuccessFields(0)
	rightResult["is_error"] = true
	rightResult["terminal_reason"] = "api_error"
	claudeRequireProgress(t, right, testClaudeLine(t, claudeSessionB, 3, "result", "success", rightResult))
	claudeRequireResult(t, right, ResultFailure, claudeSessionB)
	claudeRequireResult(t, left, ResultSuccess, claudeSessionA)
}

// A later compatible release decodes when its init reports the release
// discovery detected, and not the reference or another release.
func TestClaudeDecoderBindsInitToDiscoveredRelease(t *testing.T) {
	newer := func() Invocation {
		invocation, err := (Claude{path: "/trusted/claude", Version: "2.2.0"}).Invocation(ClaudeRequest{Prompt: "fixture", Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return invocation
	}
	fields := claudeInitFields(claudeSonnet)
	fields["claude_code_version"] = "2.2.0"
	invocation := newer()
	claudeRequireProgress(t, invocation, testClaudeLine(t, claudeSessionA, 1, "system", "init", fields))
	claudeRequireProgress(t, invocation, testClaudeLine(t, claudeSessionA, 2, "result", "success", claudeSuccessFields(0)))
	claudeRequireResult(t, invocation, ResultSuccess, claudeSessionA)
	for _, version := range []string{"2.1.337", "2.2.1", "3.0.0", "2.2"} {
		fields["claude_code_version"] = version
		if got := newer().Decode(testClaudeLine(t, claudeSessionA, 1, "system", "init", fields)); got.Kind != EventMalformed {
			t.Fatalf("init version %q decoded as %+v", version, got)
		}
	}
}

func TestClaudeLifecycleRejectsConflictingFrames(t *testing.T) {
	line := func(id int, kind, subtype string, fields claudeFields) []byte {
		return testClaudeLine(t, claudeSessionA, id, kind, subtype, fields)
	}
	init := line(1, "system", "init", claudeInitFields(claudeSonnet))
	assistant := line(2, "assistant", "", claudeAssistantFields(claudeSonnet, nil))
	success := line(3, "result", "success", claudeSuccessFields(0))
	for _, tc := range []struct {
		name    string
		before  [][]byte
		invalid []byte
	}{
		{"canonical duplicate UUID", [][]byte{init}, line(5, "system", "status", claudeFields{"uuid": "B15F1110-6715-4490-BA42-000000000001", "status": nil})},
		{"second init", [][]byte{init}, line(5, "system", "init", claudeInitFields(claudeSonnet))},
		{"foreign session after init", [][]byte{init}, testClaudeLine(t, claudeSessionB, 5, "assistant", "", claudeAssistantFields(claudeSonnet, nil))},
		{"missing record uuid", nil, line(5, "system", "init", claudeFields{"uuid": nil})},
		{"no assistant before init", nil, assistant},
		{"success before init", nil, success},
		{"unknown type", [][]byte{init}, line(5, "imposter", "", nil)},
		{"unknown system subtype", [][]byte{init, success}, line(5, "system", "imposter", nil)},
		{"result gap", [][]byte{init}, line(5, "result", "success", claudeSuccessFields(1))},
		{"duplicate result index", [][]byte{init, success}, line(5, "result", "success", claudeSuccessFields(0))},
		{"later result without task origin", [][]byte{init, success}, line(5, "result", "success", claudeFields{
			"result_index": 1, "is_error": false, "num_turns": 1, "result": "unexpected", "permission_denials": []any{}, "stop_reason": nil,
		})},
		{"task origin before primary result", [][]byte{init}, line(5, "result", "success", claudeFields{
			"result_index": 0, "is_error": false, "num_turns": 1, "result": "unexpected", "permission_denials": []any{}, "stop_reason": nil,
			"origin": claudeFields{"kind": "task-notification"},
		})},
		{"subagent result masquerading as parent", [][]byte{init}, line(5, "result", "success", claudeFields{
			"result_index": 0, "is_error": false, "num_turns": 1, "result": "unexpected", "permission_denials": []any{}, "stop_reason": nil,
			"parent_tool_use_id": "agent_tool",
		})},
		{"main message with agent ID", [][]byte{init}, line(5, "assistant", "", claudeFields{
			"parent_tool_use_id": nil, "agent_id": "agent-fixture", "message": claudeAssistantFields(claudeSonnet, nil)["message"],
		})},
		{"empty subagent parent", [][]byte{init}, line(5, "assistant", "", claudeAssistantFields(claudeSonnet, ""))},
		{"bad user content", [][]byte{init}, line(5, "user", "", claudeFields{
			"parent_tool_use_id": nil, "message": claudeFields{"role": "user", "content": true},
		})},
		{"bad assistant metadata", [][]byte{init}, line(5, "assistant", "", claudeFields{
			"parent_tool_use_id": nil, "message": claudeFields{"role": "assistant", "content": []any{}},
		})},
		{"bad notification payload", [][]byte{init}, line(5, "system", "informational", claudeFields{"content": 1})},
		{"bad progress payload", [][]byte{init}, line(5, "rate_limit_event", "", claudeFields{"rate_limit_info": "allowed"})},
		{"negative tool progress time", [][]byte{init, success}, line(5, "tool_progress", "", claudeFields{
			"tool_name": "Bash", "tool_use_id": "toolu_bash", "elapsed_time_seconds": -1,
			"parent_tool_use_id": nil, "heartbeat": true,
		})},
		{"task notification before init", nil, line(5, "system", "task_notification", claudeFields{"status": "completed", "task_id": "agent", "summary": "done"})},
		{"unrecognized result subtype", [][]byte{init}, line(5, "result", "unrecognized", claudeSuccessFields(0))},
		{"success missing text", [][]byte{init}, line(5, "result", "success", claudeResultOnly("result", nil))},
		{"error with false error flag", [][]byte{init}, line(5, "result", "error_max_turns", claudeSuccessFields(0))},
		{"array denial without tool id", [][]byte{init}, line(5, "result", "success", claudeResultOnly("permission_denials",
			[]claudeFields{{"tool_name": "Edit", "tool_input": claudeFields{}}}))},
		{"origin without discriminator", [][]byte{init}, line(5, "result", "success", claudeResultOnly("origin", claudeFields{}))},
		{"malformed permission denial", [][]byte{init, success}, line(5, "system", "permission_denied", claudeFields{"tool_name": "Edit"})},
		{"bad permission mode", nil, line(5, "system", "init", claudeFields{
			"model": claudeSonnet, "cwd": "/owned", "permissionMode": "bypassPermissions", "claude_code_version": "2.1.337",
		})},
		{"wrong protocol version in init", nil, line(5, "system", "init", claudeFields{
			"model": claudeSonnet, "cwd": "/owned", "permissionMode": "dontAsk", "claude_code_version": "2.1.336",
		})},
		{"init version differs from the discovered release", nil, line(5, "system", "init", claudeFields{
			"model": claudeSonnet, "cwd": "/owned", "permissionMode": "dontAsk", "claude_code_version": "2.1.341",
		})},
		{"malformed init version", nil, line(5, "system", "init", claudeFields{
			"model": claudeSonnet, "cwd": "/owned", "permissionMode": "dontAsk", "claude_code_version": "2.1.337 (Claude Code)",
		})},
		{"relative worktree evidence", nil, line(5, "system", "init", claudeFields{
			"model": claudeSonnet, "cwd": "relative", "permissionMode": "dontAsk", "claude_code_version": "2.1.337",
		})},
		{"bad JSON", [][]byte{init}, []byte(`{"type":"result"`)},
		{"duplicate key", [][]byte{init}, []byte(`{"type":"result","type":"system"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocation := testClaudeInvocation(t, claudeSonnet)
			claudeRequireProgress(t, invocation, tc.before...)
			if got := invocation.Decode(tc.invalid); got.Kind != EventMalformed || got.Result != nil {
				t.Fatalf("invalid frame accepted: %+v", got)
			}
			if got := invocation.Decode(success); got.Kind != EventMalformed {
				t.Fatalf("later output repaired stream: %+v", got)
			}
			if got, complete := invocation.Finalize(); got != nil || complete {
				t.Fatalf("invalid lifecycle finalized: %+v, %v", got, complete)
			}
		})
	}
}

func TestClaudeProgressAndBackgroundTurns(t *testing.T) {
	line := func(id int, kind, subtype string, fields claudeFields) []byte {
		return testClaudeLine(t, claudeSessionA, id, kind, subtype, fields)
	}
	invocation := testClaudeInvocation(t, claudeSonnet)
	claudeRequireProgress(t, invocation,
		line(1, "system", "informational", claudeFields{"content": "startup", "level": "warning"}),
		line(2, "system", "hook_started", claudeFields{"hook_id": "fixture"}),
		line(3, "system", "hook_progress", claudeFields{"hook_id": "fixture"}),
		line(4, "system", "hook_response", claudeFields{"hook_id": "fixture", "outcome": "success"}),
		line(5, "system", "plugin_install", claudeFields{"status": "completed"}),
		line(6, "auth_status", "", claudeFields{"output": []string{}}),
		line(7, "system", "init", claudeInitFields(claudeSonnet+"[1m]")),
		line(8, "system", "status", claudeFields{"status": "compacting", "permissionMode": "dontAsk"}),
		line(9, "system", "compact_boundary", claudeFields{"compact_metadata": claudeFields{"trigger": "auto", "pre_tokens": 99}}),
		line(10, "system", "api_retry", claudeFields{"attempt": 1, "error": "overloaded"}),
		line(11, "rate_limit_event", "", claudeFields{"rate_limit_info": claudeFields{"status": "allowed_warning"}}),
		line(12, "system", "thinking_tokens", claudeFields{"estimated_tokens": 101}),
		line(13, "system", "commands_changed", claudeFields{"commands": []string{"compact"}}),
		line(14, "assistant", "", claudeAssistantFields("<synthetic>", nil)),
		line(15, "tool_progress", "", claudeFields{"tool_name": "Read", "tool_use_id": "toolu_read", "elapsed_time_seconds": 3}),
		line(16, "user", "", claudeFields{"parent_tool_use_id": nil, "message": claudeFields{"role": "user", "content": []claudeFields{{"type": "tool_result", "tool_use_id": "toolu_read"}}}}),
		line(17, "tool_use_summary", "", claudeFields{"summary": "Read fixture."}),
		line(18, "system", "task_started", claudeFields{"task_id": "fixture"}),
		line(19, "system", "task_progress", claudeFields{"task_id": "fixture"}),
		line(20, "assistant", "", claudeAssistantFields(claudeSonnet, nil)),
		line(21, "result", "success", claudeSuccessFields(0)),
		line(22, "system", "task_updated", claudeFields{"task_id": "fixture", "patch": claudeFields{"status": "completed"}}),
		line(23, "system", "task_notification", claudeFields{"task_id": "fixture", "status": "completed", "summary": "done"}),
		line(24, "system", "background_tasks_changed", claudeFields{"tasks": []any{}}),
		line(25, "system", "session_state_changed", claudeFields{"state": "idle"}),
		line(26, "user", "", claudeFields{"shouldQuery": false, "parent_tool_use_id": nil,
			"message": claudeFields{"role": "user", "content": "held context"}}))
	claudeRequireResult(t, invocation, ResultSuccess, claudeSessionA)

	empty := claudeSuccessFields(1)
	empty["num_turns"], empty["result"] = 0, ""
	claudeRequireProgress(t, invocation, line(27, "result", "success", empty))
	if got, complete := invocation.Finalize(); got != nil || complete {
		t.Fatalf("coalesced empty result closed a pending turn: %+v, %v", got, complete)
	}
	claudeRequireProgress(t, invocation,
		line(28, "assistant", "", claudeAssistantFields(claudeSonnet, nil)),
		line(29, "result", "success", claudeSuccessFields(2)),
		line(30, "prompt_suggestion", "", claudeFields{"suggestion": "Next step"}),
		line(31, "system", "worker_shutting_down", claudeFields{"reason": "host_exit"}),
		line(33, "system", "files_persisted", claudeFields{"files": []any{}, "failed": []any{}}))
	claudeRequireResult(t, invocation, ResultSuccess, claudeSessionA)

	claudeRequireProgress(t, invocation, line(34, "assistant", "", claudeAssistantFields(claudeSonnet, nil)))
	if got, complete := invocation.Finalize(); got != nil || complete {
		t.Fatalf("unfinished later main turn preserved success: %+v, %v", got, complete)
	}
}

func TestClaudePrimaryZeroTurnResult(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		followup      bool
		want          ResultStatus
	}{
		{name: "unprocessed prompt", want: ResultFailure},
		{name: "unprocessed prompt and follow-up", followup: true, want: ResultFailure},
		{name: "blank command marker", command: " ", want: ResultFailure},
		{name: "completed local command", command: "context", want: ResultSuccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocation := testClaudeInvocation(t, claudeSonnet)
			primary := claudeSuccessFields(0)
			primary["num_turns"], primary["stop_reason"] = 0, nil
			delete(primary, "terminal_reason")
			if tc.command != "" {
				primary["local_command"] = tc.command
			}
			claudeRequireProgress(t, invocation,
				testClaudeLine(t, claudeSessionA, 1, "system", "init", claudeInitFields(claudeSonnet)),
				testClaudeLine(t, claudeSessionA, 2, "result", "success", primary))
			if tc.followup {
				claudeRequireProgress(t, invocation,
					testClaudeLine(t, claudeSessionA, 3, "result", "success", claudeSuccessFields(1)))
			}
			claudeRequireResult(t, invocation, tc.want, claudeSessionA)
		})
	}
}

func TestClaudeRequiredStopReason(t *testing.T) {
	for _, tc := range []struct {
		subtype string
		fields  claudeFields
	}{
		{"success", claudeSuccessFields(0)},
		{"error_during_execution", claudeStartupErrorFields()},
	} {
		t.Run(tc.subtype, func(t *testing.T) {
			invocation := testClaudeInvocation(t, claudeSonnet)
			if tc.subtype == "success" {
				claudeRequireProgress(t, invocation,
					testClaudeLine(t, claudeSessionA, 1, "system", "init", claudeInitFields(claudeSonnet)))
			}
			delete(tc.fields, "stop_reason")
			if got := invocation.Decode(testClaudeLine(t, claudeSessionA, 2, "result", tc.subtype, tc.fields)); got.Kind != EventMalformed {
				t.Errorf("result with no stop reason accepted: %+v", got)
			}
			if got, complete := invocation.Finalize(); got != nil || complete {
				t.Fatalf("result with no stop reason finalized: %+v, %v", got, complete)
			}
		})
	}
}

func TestClaudeToolHeartbeatAfterResult(t *testing.T) {
	for _, tc := range []struct {
		name, tool, toolID string
		parent             any
		heartbeat, opens   bool
	}{
		{"foreground tool heartbeat", "Bash", "toolu_bash", nil, true, true},
		{"foreground Agent heartbeat", "Agent", "toolu_agent", nil, true, true},
		{"subagent tool progress", "Bash", "toolu_bash", "toolu_agent", false, false},
		{"attributed subagent heartbeat", "Bash", "toolu_bash", "toolu_agent", true, false},
		{"teardown hook heartbeat", "SessionEnd", "hook-fixture", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocation := testClaudeInvocation(t, claudeSonnet)
			claudeRequireProgress(t, invocation,
				testClaudeLine(t, claudeSessionA, 1, "system", "init", claudeInitFields(claudeSonnet)),
				testClaudeLine(t, claudeSessionA, 2, "result", "success", claudeSuccessFields(0)),
				testClaudeLine(t, claudeSessionA, 3, "tool_progress", "", claudeFields{
					"tool_name": tc.tool, "tool_use_id": tc.toolID, "elapsed_time_seconds": 30,
					"parent_tool_use_id": tc.parent, "heartbeat": tc.heartbeat,
				}))
			if tc.opens {
				if got, complete := invocation.Finalize(); got != nil || complete {
					t.Errorf("unfinished foreground tool preserved success: %+v, %v", got, complete)
				}
				claudeRequireProgress(t, invocation,
					testClaudeLine(t, claudeSessionA, 4, "result", "success", claudeSuccessFields(1)))
			}
			claudeRequireResult(t, invocation, ResultSuccess, claudeSessionA)
		})
	}
}

func TestClaudeResultFailureEvidence(t *testing.T) {
	line := func(id int, kind, subtype string, fields claudeFields) []byte {
		return testClaudeLine(t, claudeSessionA, id, kind, subtype, fields)
	}
	init := line(1, "system", "init", claudeInitFields(claudeSonnet))
	success := line(2, "result", "success", claudeSuccessFields(0))
	for _, tc := range []struct {
		name string
		tail []byte
	}{
		{"late permission denial", line(3, "system", "permission_denied", claudeFields{"tool_name": "Edit", "tool_use_id": "denied"})},
		{"settings warning", line(3, "system", "informational", claudeFields{"content": "fixture settings skipped", "level": "warning", "tag": "settings_not_in_effect"})},
		{"hook failure", line(3, "system", "hook_response", claudeFields{"outcome": "error", "hook_id": "fixture"})},
		{"lost session writes", line(3, "system", "session_writes_lost", claudeFields{"lost": []string{"transcript"}})},
		{"rate limit rejection", line(3, "rate_limit_event", "", claudeFields{"rate_limit_info": claudeFields{"status": "rejected"}})},
		{"reported fallback", line(3, "system", "model_refusal_fallback", claudeFields{"original_model": claudeSonnet, "fallback_model": "claude-haiku-5-5"})},
		{"model refusal", line(3, "system", "model_refusal_no_fallback", claudeFields{"original_model": claudeSonnet})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocation := testClaudeInvocation(t, claudeSonnet)
			claudeRequireProgress(t, invocation, init, success, tc.tail)
			claudeRequireResult(t, invocation, ResultFailure, claudeSessionA)
		})
	}
	for _, tc := range []struct {
		name, requested, observed string
	}{
		{"exact model versus init", "claude-opus-5-5", claudeSonnet},
		{"exact model versus main use", claudeSonnet, "claude-haiku-5-5"},
		{"alias changes after init", "sonnet", "claude-haiku-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocation := testClaudeInvocation(t, tc.requested)
			claudeRequireProgress(t, invocation, init, line(5, "assistant", "", claudeAssistantFields(tc.observed, nil)), success)
			claudeRequireResult(t, invocation, ResultFailure, claudeSessionA)
		})
	}

	invocation := testClaudeInvocation(t, claudeSonnet)
	claudeRequireProgress(t, invocation, init, line(2, "result", "success", claudeResultOnly("stop_reason", "tool_use")))
	claudeRequireResult(t, invocation, ResultFailure, claudeSessionA)

	invocation = testClaudeInvocation(t, claudeSonnet)
	claudeRequireProgress(t, invocation, init, line(2, "result", "success", claudeResultOnly("api_error_status", 503)))
	claudeRequireResult(t, invocation, ResultFailure, claudeSessionA)

	invocation = testClaudeInvocation(t, claudeSonnet)
	result := claudeSuccessFields(0)
	result["permission_denials"] = []claudeFields{{"tool_name": "Edit", "tool_use_id": "denied", "tool_input": claudeFields{}}}
	claudeRequireProgress(t, invocation, init, line(2, "result", "success", result),
		line(3, "result", "success", claudeSuccessFields(1)))
	claudeRequireResult(t, invocation, ResultFailure, claudeSessionA)

	invocation = testClaudeInvocation(t, claudeSonnet)
	claudeRequireProgress(t, invocation, line(1, "result", "error_during_execution", claudeStartupErrorFields()))
	claudeRequireResult(t, invocation, ResultFailure, "")

	invocation = testClaudeInvocation(t, "")
	claudeRequireProgress(t, invocation, init, line(2, "assistant", "", claudeAssistantFields("claude-opus-5-5", nil)),
		line(3, "result", "success", claudeSuccessFields(0)))
	claudeRequireResult(t, invocation, ResultSuccess, claudeSessionA)
}

func TestClaudePartialToolDenialsPreserveGlobalFailureGates(t *testing.T) {
	adapter := Claude{path: "/trusted/claude", Version: "2.1.337"}
	_, err := adapter.Invocation(ClaudeRequest{
		Prompt: "fixture", Timeout: time.Second, ReadOnly: true, PartialToolDenials: true,
	})
	if !errors.Is(err, ErrClaudeInvocation) {
		t.Fatalf("partial denials bypassed unavailable read-only permissions: %v", err)
	}
	for _, scenario := range []string{
		"verified denial", "top-level failure", "model mismatch", "invalid denial", "no terminal record",
	} {
		t.Run(scenario, func(t *testing.T) {
			invocation, err := (Claude{path: "/trusted/claude", Version: "2.1.337"}).Invocation(ClaudeRequest{
				Prompt: "fixture", Model: claudeSonnet, Timeout: time.Second, PartialToolDenials: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			model := claudeSonnet
			if scenario == "model mismatch" {
				model = "claude-haiku-5-5"
			}
			claudeRequireProgress(t, invocation,
				testClaudeLine(t, claudeSessionA, 1, "system", "init", claudeInitFields(model)))
			fields := claudeSuccessFields(0)
			denial := claudeFields{"tool_name": "Bash", "tool_use_id": "toolu_fixture", "tool_input": claudeFields{}}
			fields["permission_denials"] = []claudeFields{denial}
			switch scenario {
			case "top-level failure":
				fields["is_error"] = true
			case "invalid denial":
				delete(denial, "tool_use_id")
				if result := invocation.Decode(testClaudeLine(t, claudeSessionA, 2, "result", "success", fields)); result.Kind != EventMalformed {
					t.Fatalf("invalid denial attributed an observation: %+v", result)
				}
				if got, complete := invocation.Finalize(); got != nil || complete {
					t.Fatalf("malformed stream finalized as %+v, %t", got, complete)
				}
				return
			case "no terminal record":
				if got, complete := invocation.Finalize(); got != nil || complete {
					t.Fatalf("incomplete stream finalized as %+v, %t", got, complete)
				}
				return
			}
			claudeRequireProgress(t, invocation, testClaudeLine(t, claudeSessionA, 2, "result", "success", fields))
			want := ResultFailure
			if scenario == "verified denial" {
				want = ResultSuccess
			}
			claudeRequireResult(t, invocation, want, claudeSessionA)
		})
	}
}

func TestClaudeReadOnlyInvocationAppliesDiscoveredToolRestrictions(t *testing.T) {
	const readOnlyOptions = "  --restricted                 Restrict settings and tools\n" +
		"  --strict-mcp-config          Ignore ambient MCP configuration\n" +
		"  --tools <tools>              Restrict available tools\n"
	adapter, err := DiscoverClaude(t.Context(), claudeProbeFixture(t, "2.1.337 (Claude Code)", claudeFixtureHelp+readOnlyOptions))
	if err != nil {
		t.Fatal(err)
	}
	req := ClaudeRequest{Prompt: "Read the owned worktree.", Timeout: time.Second, ReadOnly: true}
	invocation, err := adapter.Invocation(req)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--print", "--verbose", "--input-format=text", "--output-format=stream-json",
		"--permission-mode=dontAsk", "--permission-prompts=none", "--restricted", "--strict-mcp-config", "--tools=Read,Glob,Grep"}
	if !slices.Equal(invocation.Args, want) || invocation.Stdin != req.Prompt {
		t.Fatalf("read-only invocation = %+v", invocation.Args)
	}
	req.Permission = ClaudeAcceptEdits
	if _, err := adapter.Invocation(req); !errors.Is(err, ErrClaudeInvocation) {
		t.Fatalf("read-only request accepted an editing permission: %v", err)
	}
}

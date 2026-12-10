package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/tracking"
)

const claudeFixtureSession = "72a0d090-e86c-4dce-aebb-651064ac911f"
const claudeFixtureModel = "claude-sonnet-5-5"

func claudeFrame(t *testing.T, index int, kind string, fields map[string]any) string {
	t.Helper()
	fields["type"] = kind
	fields["session_id"] = claudeFixtureSession
	fields["uuid"] = fmt.Sprintf("32a0d090-e86c-4dce-aebb-%012d", index)
	data, err := json.Marshal(fields)
	resourceOK(t, err)
	return string(data) + "\n"
}

func claudeInit(t *testing.T, index int, cwd, model, permission string) string {
	return claudeFrame(t, index, "system", map[string]any{"subtype": "init", "cwd": cwd,
		"model": model, "permissionMode": permission, "claude_code_version": "2.1.337"})
}

func claudeAssistant(t *testing.T, index int, model, text string, parent any) string {
	fields := map[string]any{"parent_tool_use_id": parent,
		"message": map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant",
			"model": model, "content": []map[string]any{{"type": "text", "text": text}}}}
	if parent != nil {
		fields["agent_id"] = "agent-fixture"
	}
	return claudeFrame(t, index, "assistant", fields)
}

func claudeResult(t *testing.T, frame, index int, status string, extras map[string]any) string {
	fields := map[string]any{
		"subtype": status, "is_error": status != "success", "result_index": index,
		"num_turns": 1, "stop_reason": "end_turn", "terminal_reason": "completed",
		"permission_denials": []any{},
	}
	if status == "success" {
		fields["result"] = "fixture result"
	} else {
		fields["errors"] = []string{"fixture provider failure"}
		fields["terminal_reason"] = "api_error"
	}
	for key, value := range extras {
		fields[key] = value
	}
	return claudeFrame(t, frame, "result", fields)
}

func claudeFixture(t *testing.T, execution string) harness.Claude {
	t.Helper()
	executable := filepath.Join(t.TempDir(), "claude fixture with spaces")
	const probe = `#!/bin/sh
set -eu
case "$#:$1" in
  "1:--version") printf '2.1.337 (Claude Code)\n'; exit ;;
  "1:--help")
    /bin/cat <<'CLAUDE_HELP'
Usage: claude [options] [command] [prompt]
  --input-format <format>        Input (choices: "text", "stream-json")
  --output-format <format>       Output (choices: "text", "json", "stream-json")
  --permission-mode <mode>        Permission mode (choices: "acceptEdits", "dontAsk", "plan")
  --permission-prompts <target>   Who answers prompts (choices: "host", "none", default: "host")
  --model <model>                Model for this session
  --settings <file-or-json>      Additional settings
  -p, --print                    Print and exit
  --verbose                      Verbose output
CLAUDE_HELP
    exit ;;
esac
`
	resourceOK(t, os.WriteFile(executable, []byte(probe+execution), 0700))
	adapter, err := harness.DiscoverClaude(t.Context(), executable)
	resourceOK(t, err)
	return adapter
}

func TestClaudeAdapterSmoke(t *testing.T) {
	const credential = "opaque synthetic credential"
	const prompt = "Inspect `literal` worktree's contents.\n$(synthetic) ; preserve bytes\n\n"
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "unused native config"))
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", credential)
	t.Setenv("ANTHROPIC_API_KEY", credential)
	t.Setenv("SHIPIT_TEST_UNINHERITED", credential)
	f := newResourceFixture(t)
	run := f.run(t, "Claude provider fixture")
	bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"db:claude"})
	resourceOK(t, err)
	before, err := f.local.GetTask(f.owner, run.TaskID)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)

	fixture := t.TempDir()
	promptFile := filepath.Join(fixture, "expected prompt")
	launchLog := filepath.Join(fixture, "launch log")
	resourceOK(t, os.WriteFile(promptFile, []byte(prompt), 0600))
	extras := map[string]any{"origin": map[string]any{"kind": "task-notification"}}
	stdout := claudeFrame(t, 1, "system", map[string]any{"subtype": "informational", "level": "notice", "content": "startup"}) +
		claudeInit(t, 2, bundle.Worktree, claudeFixtureModel, "acceptEdits") +
		claudeAssistant(t, 3, claudeFixtureModel, "APPROVED. "+credential, nil) +
		claudeResult(t, 4, 0, "success", nil) +
		claudeFrame(t, 5, "system", map[string]any{"subtype": "task_notification", "task_id": "agent-fixture", "status": "completed", "output_file": "", "summary": "fixture"}) +
		claudeAssistant(t, 6, "claude-haiku-5-5", "subagent model allowed", "toolu_agent") +
		claudeAssistant(t, 7, claudeFixtureModel, "follow-up turn", nil) +
		claudeResult(t, 8, 1, "success", extras) +
		claudeFrame(t, 9, "prompt_suggestion", map[string]any{"suggestion": "follow up"})
	q := codexShellLiteral
	adapter := claudeFixture(t, `test "$#" -eq 8
test "$1" = --print
test "$2" = --verbose
test "$3" = --input-format=text
test "$4" = --output-format=stream-json
test "$5" = --permission-mode=acceptEdits
test "$6" = --permission-prompts=none
test "$7" = `+q("--model=sonnet")+`
test "$8" = `+q(`--settings={"fallbackModel":[],"switchModelsOnFlag":false}`)+`
test "$(pwd -P)" = `+q(bundle.Worktree)+`
test "${HOME-}" = `+q(os.Getenv("HOME"))+`
test "${CLAUDE_CONFIG_DIR-}" = `+q(os.Getenv("CLAUDE_CONFIG_DIR"))+`
test "${PATH-}" = `+q(os.Getenv("PATH"))+`
test -z "${CLAUDE_CODE_OAUTH_TOKEN-}${ANTHROPIC_API_KEY-}${SHIPIT_TEST_UNINHERITED-}"
/usr/bin/cmp -s - `+q(promptFile)+`
printf 'launch\n' >> `+q(launchLog)+`
printf '%s' `+q(stdout)+`
printf '%s\n' `+q("diagnostic "+credential)+` >&2
`)
	invocation, err := adapter.Invocation(harness.ClaudeRequest{
		Prompt: prompt, Model: "sonnet", Permission: harness.ClaudeAcceptEdits,
		Timeout: 5 * time.Second, SensitiveValues: []string{credential},
	})
	resourceOK(t, err)
	got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceOK(t, err)
	if got.Completion == nil || got.Completion.Outcome != tracking.HarnessSucceeded ||
		got.Completion.Result == nil || got.Completion.Result.Continuation != (harness.Continuation{SessionID: claudeFixtureSession}) ||
		!reflect.DeepEqual(got.Completion.Observations, []harness.EventKind{
			harness.EventProgress, harness.EventProgress, harness.EventProgress, harness.EventProgress,
			harness.EventProgress, harness.EventProgress, harness.EventProgress, harness.EventProgress, harness.EventProgress,
			harness.EventResult,
		}) {
		t.Fatalf("unexpected Claude completion %+v", got.Completion)
	}
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceError(t, err, tracking.ErrConflict)
	launched, err := os.ReadFile(launchLog)
	resourceOK(t, err)
	if string(launched) != "launch\n" {
		t.Fatal("Claude adapter did not execute exactly once")
	}
	after, err := f.local.GetTask(f.owner, run.TaskID)
	resourceOK(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("provider completion or agent text changed workflow")
	}
	_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
	resourceError(t, err, tracking.ErrNotFound)

	f.reopen(t)
	runner, err = NewRunner(f.resources)
	resourceOK(t, err)
	saved, err := runner.Get(f.owner, run.ID)
	resourceOK(t, err)
	if !reflect.DeepEqual(saved, got) {
		t.Fatal("Claude completion changed after bbolt reopen")
	}
	artifacts, err := tracking.OpenArtifacts(f.local, f.data)
	resourceOK(t, err)
	for _, stream := range []struct {
		output tracking.HarnessOutput
		want   string
	}{
		{got.Completion.Stdout, stdout},
		{got.Completion.Stderr, "diagnostic " + credential + "\n"},
	} {
		raw := readHarnessArtifact(t, artifacts, run, stream.output.Artifact)
		want := strings.ReplaceAll(stream.want, credential, strings.Repeat("\x00", len(credential)))
		if !stream.output.Redacted || stream.output.Truncated || raw != want || strings.Contains(raw, prompt) {
			t.Fatal("Claude stream did not preserve its sanitized contents")
		}
	}
	released, err := f.resources.Release(t.Context(), f.owner, run.ID)
	resourceOK(t, err)
	if released.State != tracking.ResourcesReleased {
		t.Fatalf("Claude run did not permit separate owned cleanup: %+v", released)
	}
	t.Log("synthetic Claude discovery and print used literal argv, bounded stdin, native environment paths and the exact worktree; two ordered results and sanitized evidence survived bbolt reopen")
}

func TestClaudeRunnerFinalizationBoundaries(t *testing.T) {
	start := claudeInit(t, 1, "/owned", claudeFixtureModel, "dontAsk")
	valid := start + claudeResult(t, 2, 0, "success", nil)
	notices := strings.Builder{}
	for i := 2; i < harness.MaxObservations; i++ {
		notices.WriteString(claudeFrame(t, i+1, "system", map[string]any{
			"subtype": "informational", "level": "info", "content": "bounded observation",
		}))
	}
	lateDenial := claudeFrame(t, 3, "system", map[string]any{
		"subtype": "permission_denied", "tool_name": "Edit", "tool_use_id": "toolu_denied",
	})
	for _, tc := range []struct {
		name, output string
		outcome      tracking.HarnessOutcome
		finalize     bool
		last         harness.EventKind
	}{
		{"late denial", valid + lateDenial, tracking.HarnessReportedFailure, true, harness.EventResult},
		{"clean missing result", "", tracking.HarnessMissingResult, true, ""},
		{"unfinished follow-up", valid + claudeAssistant(t, 3, claudeFixtureModel, "follow-up", nil), tracking.HarnessInvalidOutput, true, harness.EventProgress},
		{"partial after result", valid + "{\"type\":\"system\"}", tracking.HarnessInvalidOutput, false, harness.EventPartial},
		{"invalid after result", valid + "{bad JSON}\n", tracking.HarnessInvalidOutput, false, harness.EventMalformed},
		{"exact observation limit leaves no space for result", valid + notices.String(), tracking.HarnessInvalidOutput, true, harness.EventLimit},
		{"exceeded observation limit", valid + notices.String() + lateDenial, tracking.HarnessInvalidOutput, false, harness.EventLimit},
		{"capture truncation", valid, tracking.HarnessInvalidOutput, false, harness.EventOversized},
		{"known sensitive continuation", valid, tracking.HarnessSucceeded, true, harness.EventResult},
		{"malformed finalized result", valid, tracking.HarnessInvalidOutput, true, harness.EventProgress},
		{"two terminal producers", "{\"type\":\"result\",\"status\":\"success\"}\n", tracking.HarnessInvalidOutput, true, harness.EventResult},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, tc.name)
			_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			runner, err := NewRunner(f.resources)
			resourceOK(t, err)
			execution := "printf '%s' " + codexShellLiteral(tc.output) + "\n"
			if tc.name == "capture truncation" {
				execution += "/usr/bin/head -c 1100000 /dev/zero\n"
			}
			claude := claudeFixture(t, execution)
			invocation, err := claude.Invocation(harness.ClaudeRequest{Model: claudeFixtureModel, Prompt: "fixture", Timeout: 4 * time.Second})
			resourceOK(t, err)
			finalCalls := 0
			finalize := invocation.Finalize
			invocation.Finalize = func() (*harness.Result, bool) {
				finalCalls++
				if tc.name == "malformed finalized result" {
					return &harness.Result{Status: "unknown"}, true
				}
				return finalize()
			}
			if tc.name == "known sensitive continuation" {
				invocation.SensitiveValues = []string{claudeFixtureSession}
			}
			if tc.name == "two terminal producers" {
				invocation.Decode = harness.DecodeJSONEvent
			}
			got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
			resourceOK(t, err)
			if got.Completion == nil || got.Completion.Outcome != tc.outcome ||
				got.Completion.Stdout.Truncated != (tc.name == "capture truncation") {
				t.Fatalf("unexpected completion %+v", got.Completion)
			}
			wantCalls := 0
			if tc.finalize {
				wantCalls = 1
			}
			if finalCalls != wantCalls {
				t.Fatalf("finalizer called %d times, want %d", finalCalls, wantCalls)
			}
			observations := got.Completion.Observations
			if tc.last != "" && (len(observations) == 0 || observations[len(observations)-1] != tc.last) {
				t.Fatalf("wrong terminal observation: %+v", observations)
			}
			if tc.outcome == tracking.HarnessSucceeded {
				if got.Completion.Result == nil || got.Completion.Result.Continuation != (harness.Continuation{}) ||
					!got.Completion.Stdout.Redacted {
					t.Fatalf("sensitive continuation or artifact was retained: %+v", got.Completion)
				}
			} else if tc.outcome == tracking.HarnessReportedFailure {
				if got.Completion.Result == nil || got.Completion.Result.Status != harness.ResultFailure ||
					got.Completion.Result.Continuation.SessionID != claudeFixtureSession {
					t.Fatalf("late denial did not become failure evidence: %+v", got.Completion)
				}
			} else if got.Completion.Result != nil {
				t.Fatalf("incomplete output retained a result: %+v", got.Completion)
			}
			_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
			resourceError(t, err, tracking.ErrNotFound)
		})
	}
}

// claudeTypeFirst moves the frame type to the leading member, as Claude Code
// emits it. The fixture helpers otherwise marshal members in sorted order.
func claudeTypeFirst(frame, kind string) string {
	member := `"type":"` + kind + `"`
	return "{" + member + "," + strings.Replace(strings.TrimPrefix(frame, "{"), ","+member, "", 1)
}

func TestClaudeRunnerSkipsOversizedMessageRecords(t *testing.T) {
	big := strings.Repeat("o", harness.MaxLineBytes+1024)
	start := claudeInit(t, 1, "/owned", claudeFixtureModel, "dontAsk")
	toolUse := claudeTypeFirst(claudeAssistant(t, 2, claudeFixtureModel, big, nil), "assistant")
	toolResult := claudeTypeFirst(claudeFrame(t, 3, "user", map[string]any{"parent_tool_use_id": nil, "message": map[string]any{"role": "user",
		"content": []map[string]any{{"type": "tool_result", "tool_use_id": "toolu_fixture", "content": big}}}}), "user")
	result := claudeResult(t, 4, 0, "success", nil)
	p, o, x := harness.EventProgress, harness.EventOversizedProgress, harness.EventOversized
	for _, tc := range []struct {
		name, output string
		outcome      tracking.HarnessOutcome
		observed     []harness.EventKind
	}{
		{"oversized tool messages", start + toolUse + toolResult + result, tracking.HarnessSucceeded,
			[]harness.EventKind{p, o, o, p, harness.EventResult}},
		{"oversized result", start + claudeTypeFirst(claudeResult(t, 4, 0, "success", map[string]any{"result": big}), "result"),
			tracking.HarnessInvalidOutput, []harness.EventKind{p, x}},
		{"oversized notice", start + claudeTypeFirst(claudeFrame(t, 2, "system", map[string]any{"subtype": "informational", "content": big}), "system") + result,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, x, p}},
		{"oversized message without leading type", start + claudeAssistant(t, 2, claudeFixtureModel, big, nil) + result,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, x, p}},
		{"oversized conflicting message", start + strings.Replace(toolUse, `"role":"assistant"`, `"role":"user"`, 1) + result,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, harness.EventMalformed, harness.EventMalformed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResourceFixture(t)
			run := f.run(t, tc.name)
			_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			runner, err := NewRunner(f.resources)
			resourceOK(t, err)
			// Large records exceed a single argv string on Linux.
			stream := filepath.Join(t.TempDir(), "stdout")
			resourceOK(t, os.WriteFile(stream, []byte(tc.output), 0600))
			claude := claudeFixture(t, "/bin/cat "+codexShellLiteral(stream)+"\n")
			invocation, err := claude.Invocation(harness.ClaudeRequest{Model: claudeFixtureModel, Prompt: "fixture", Timeout: 4 * time.Second})
			resourceOK(t, err)
			got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
			resourceOK(t, err)
			if got.Completion == nil || got.Completion.Outcome != tc.outcome || !reflect.DeepEqual(got.Completion.Observations, tc.observed) {
				t.Fatalf("unexpected completion %+v", got.Completion)
			}
		})
	}
}

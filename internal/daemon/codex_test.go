package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/tracking"
)

const codexFixtureThread = "0199a213-81c0-7800-8aa1-bbab2a035a53"
const codexFixtureStart = `{"type":"thread.started","thread_id":"` + codexFixtureThread + `"}
{"type":"turn.started"}
`
const codexFixtureComplete = `{"type":"turn.completed","usage":{"input_tokens":15,"cached_input_tokens":0,"output_tokens":7,"reasoning_output_tokens":2}}
`

func codexShellLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func codexFixture(t *testing.T, execution string) harness.Codex {
	t.Helper()
	executable := filepath.Join(t.TempDir(), "codex fixture")
	const probe = `#!/bin/sh
set -eu
case "$*" in
  "--version") printf 'codex-cli 0.174.0\n'; exit ;;
  "exec --help")
    /bin/cat <<'CODEX_HELP'
Usage: codex exec [OPTIONS] [PROMPT]
  [PROMPT] Instructions are read from stdin when - is passed.
  -m, --model <MODEL>       Model selection
  -s, --sandbox <SANDBOX_MODE>
          [possible values: read-only, workspace-write, danger-full-access]
      --color <COLOR>
          [possible values: always, never, auto]
      --json                Print events to stdout as JSONL
CODEX_HELP
    exit ;;
esac
`
	resourceOK(t, os.WriteFile(executable, []byte(probe+execution), 0700))
	adapter, err := harness.DiscoverCodex(t.Context(), executable)
	resourceOK(t, err)
	return adapter
}

func TestCodexAdapterSmoke(t *testing.T) {
	const credential = "opaque synthetic credential"
	const prompt = "Inspect `literal` worktree's contents.\n$(synthetic) ; preserve bytes\n\n"
	const model = "--synthetic 'quoted' ; $(literal model)"
	t.Setenv("OPENAI_API_KEY", credential)
	t.Setenv("SHIPIT_TEST_UNINHERITED", "fixture variable")

	f := newResourceFixture(t)
	run := f.run(t, "Codex provider fixture")
	bundle, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, []string{"db:codex"})
	resourceOK(t, err)
	before, err := f.local.GetTask(f.owner, run.TaskID)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)

	fixture := t.TempDir()
	expectedPrompt := filepath.Join(fixture, "expected prompt")
	launchLog := filepath.Join(fixture, "launch log")
	resourceOK(t, os.WriteFile(expectedPrompt, []byte(prompt), 0600))
	stdout := codexFixtureStart +
		`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"APPROVED. ` + credential + `"}}
` + codexFixtureComplete
	adapter := codexFixture(t, `test "$#" -eq 6
test "$1" = exec
test "$2" = --json
test "$3" = --color=never
test "$4" = --sandbox=workspace-write
test "$5" = `+codexShellLiteral("--model="+model)+`
test "$6" = -
test "$(pwd -P)" = `+codexShellLiteral(bundle.Worktree)+`
test "${HOME-}" = `+codexShellLiteral(os.Getenv("HOME"))+`
test "${CODEX_HOME-}" = `+codexShellLiteral(os.Getenv("CODEX_HOME"))+`
test "${PATH-}" = `+codexShellLiteral(os.Getenv("PATH"))+`
test -z "${OPENAI_API_KEY-}${SHIPIT_TEST_UNINHERITED-}"
/usr/bin/cmp -s - `+codexShellLiteral(expectedPrompt)+`
printf 'launch\n' >> `+codexShellLiteral(launchLog)+`
printf '%s' `+codexShellLiteral(stdout)+`
printf '%s\n' `+codexShellLiteral("diagnostic "+credential)+` >&2
`)
	invocation, err := adapter.Invocation(harness.CodexRequest{
		Prompt: prompt, Model: model, Access: harness.CodexWorkspaceWrite, Timeout: 5 * time.Second, SensitiveValues: []string{credential},
	})
	resourceOK(t, err)
	got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceOK(t, err)
	if got.Completion == nil || got.Completion.Outcome != tracking.HarnessSucceeded ||
		got.Completion.Result == nil || got.Completion.Result.Continuation != (harness.Continuation{SessionID: codexFixtureThread}) ||
		!reflect.DeepEqual(got.Completion.Observations, []harness.EventKind{harness.EventProgress, harness.EventProgress, harness.EventProgress, harness.EventResult}) {
		t.Fatalf("unexpected Codex completion %+v", got.Completion)
	}
	_, err = runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
	resourceError(t, err, tracking.ErrConflict)
	launched, err := os.ReadFile(launchLog)
	resourceOK(t, err)
	if string(launched) != "launch\n" {
		t.Fatal("Codex adapter did not execute exactly once")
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
		t.Fatal("Codex completion changed after bbolt reopen")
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
			t.Fatal("Codex stream did not preserve its sanitized contents")
		}
	}
	released, err := f.resources.Release(t.Context(), f.owner, run.ID)
	resourceOK(t, err)
	if released.State != tracking.ResourcesReleased {
		t.Fatalf("Codex run did not permit separate owned cleanup: %+v", released)
	}
	t.Log("synthetic Codex discovery and exec used literal model arguments, bounded stdin, native environment paths and the exact Git worktree; durable evidence was verified after bbolt reopen")
}

func TestCodexRunnerRejectsUnverifiedOutput(t *testing.T) {
	f := newResourceFixture(t)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	for _, tc := range []struct {
		name, output string
		outcome      tracking.HarnessOutcome
		observed     harness.EventKind
	}{
		{"missing turn result", codexFixtureStart, tracking.HarnessMissingResult, harness.EventProgress},
		{"unknown before result", codexFixtureStart + "{\"type\":\"new.provider.event\"}\n" + codexFixtureComplete, tracking.HarnessInvalidOutput, harness.EventMalformed},
		{"completed command still running", codexFixtureStart + `{"type":"item.completed","item":{"id":"cmd","type":"command_execution","command":"ls","aggregated_output":"","exit_code":null,"status":"in_progress"}}` + "\n" + codexFixtureComplete, tracking.HarnessInvalidOutput, harness.EventMalformed},
		{"unknown after result", codexFixtureStart + codexFixtureComplete + "{\"type\":\"new.provider.event\"}\n", tracking.HarnessInvalidOutput, harness.EventMalformed},
		{"unterminated terminal", codexFixtureStart + strings.TrimSuffix(codexFixtureComplete, "\n"), tracking.HarnessInvalidOutput, harness.EventPartial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := f.run(t, tc.name)
			_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			adapter := codexFixture(t, "/bin/cat >/dev/null\nprintf '%s' "+codexShellLiteral(tc.output)+"\n")
			invocation, err := adapter.Invocation(harness.CodexRequest{Prompt: "do not approve", Timeout: 5 * time.Second})
			resourceOK(t, err)
			got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
			resourceOK(t, err)
			completion := got.Completion
			if completion == nil || completion.Outcome != tc.outcome || completion.Result != nil ||
				len(completion.Observations) == 0 || completion.Observations[len(completion.Observations)-1] != tc.observed {
				t.Fatalf("unverified stream gave %+v", completion)
			}
		})
	}
}

func TestCodexRunnerCancelsWithUnreadStdin(t *testing.T) {
	f := newResourceFixture(t)
	run := f.run(t, "cancel Codex with unread input")
	_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	marker := filepath.Join(t.TempDir(), "waiting with stdin unread")
	adapter := codexFixture(t, "printf '%s' "+codexShellLiteral(codexFixtureStart)+"\n: > "+codexShellLiteral(marker)+"\nwhile :; do :; done\n")
	invocation, err := adapter.Invocation(harness.CodexRequest{Prompt: strings.Repeat("p", harness.MaxStdinBytes), Timeout: 15 * time.Second})
	resourceOK(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type executionResult struct {
		value tracking.HarnessExecution
		err   error
	}
	finished := make(chan executionResult, 1)
	go func() {
		value, err := runner.Execute(ctx, f.owner, run.ID, run.Revision, invocation, nil)
		finished <- executionResult{value, err}
	}()
	waitHarnessFixture(t, marker)
	cancel()
	select {
	case got := <-finished:
		resourceOK(t, got.err)
		completion := got.value.Completion
		if completion == nil || completion.Outcome != tracking.HarnessCanceled || completion.Result != nil ||
			!reflect.DeepEqual(completion.Observations, []harness.EventKind{harness.EventProgress, harness.EventProgress}) {
			t.Fatalf("unexpected cancellation completion %+v", completion)
		}
	case <-time.After(5 * time.Second):
		// Always let Execute return before the fixture closes bbolt.
		<-finished
		t.Fatal("cancellation did not unblock the runner with unread stdin")
	}
	_, err = f.local.Reservations(f.settings).ActiveForTask(f.owner, run.TaskID)
	resourceError(t, err, tracking.ErrNotFound)
}

// codexCommandItem renders one command_execution lifecycle record in Codex's
// own member order, with aggregated output padded to the requested size.
func codexCommandItem(event, id, status string, output int) string {
	text, _ := json.Marshal(strings.Repeat("o", output))
	return `{"type":"` + event + `","item":{"id":"` + id + `","type":"command_execution","command":"/bin/zsh -lc 'rg -n x'","aggregated_output":` +
		string(text) + `,"exit_code":null,"status":"` + status + `"}}` + "\n"
}

func TestCodexRunnerSkipsOversizedProgressRecords(t *testing.T) {
	f := newResourceFixture(t)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	report, _ := json.Marshal(strings.Repeat("r", harness.MaxLineBytes))
	oversizedAnswer := `{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":` + string(report) + "}}\n"
	answer := `{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":"done"}}` + "\n"
	big := harness.MaxLineBytes + 1024
	tool := codexCommandItem("item.started", "cmd", "in_progress", 0) + codexCommandItem("item.completed", "cmd", "completed", big)
	padded := strings.Replace(codexFixtureComplete, `"usage"`, strings.Repeat(" ", big)+`"usage"`, 1)
	lateID := strings.Replace(codexCommandItem("item.completed", "cmd", "completed", big), `"item":{`, `"item":{`+strings.Repeat(" ", harness.MaxClassifyPrefixBytes), 1)
	reordered := `{"item":{"id":"cmd","type":"command_execution","aggregated_output":"` + strings.Repeat("o", big) + `","status":"completed"},"type":"item.completed"}` + "\n"
	genericStart := `{"type":"item.started","item":{"id":"patch","type":"tool_call","tool":"apply_patch"}}` + "\n"
	genericResult := func(bytes int) string {
		return `{"type":"item.completed","item":{"id":"patch","type":"tool_call","tool":"apply_patch","output":"` +
			strings.Repeat("o", bytes) + `"}}` + "\n"
	}
	p, o, x := harness.EventProgress, harness.EventOversizedProgress, harness.EventOversized
	for _, tc := range []struct {
		name, output string
		outcome      tracking.HarnessOutcome
		observed     []harness.EventKind
	}{
		{"oversized command output", codexFixtureStart + tool + answer + codexFixtureComplete,
			tracking.HarnessSucceeded, []harness.EventKind{p, p, p, o, p, harness.EventResult}},
		{"oversized start balances its completion", codexFixtureStart + codexCommandItem("item.started", "cmd", "in_progress", big) +
			codexCommandItem("item.completed", "cmd", "completed", 0) + answer + codexFixtureComplete,
			tracking.HarnessSucceeded, []harness.EventKind{p, p, o, p, p, harness.EventResult}},
		{"oversized start still requires completion", codexFixtureStart + codexCommandItem("item.started", "cmd", "in_progress", big) +
			answer + codexFixtureComplete, tracking.HarnessInvalidOutput, []harness.EventKind{p, p, o, p, harness.EventMalformed}},
		{"oversized record keeps status validation", codexFixtureStart + codexCommandItem("item.completed", "cmd", "in_progress", big) +
			codexFixtureComplete, tracking.HarnessInvalidOutput, []harness.EventKind{p, p, harness.EventMalformed, harness.EventMalformed}},
		{"oversized generic tool result", codexFixtureStart + genericStart + genericResult(big) + codexFixtureComplete,
			tracking.HarnessSucceeded, []harness.EventKind{p, p, p, o, harness.EventResult}},
		{"oversized generic tool without matching start", codexFixtureStart + genericResult(big) + codexFixtureComplete,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, p, harness.EventMalformed, harness.EventMalformed}},
		{"generic tool beyond the absolute ceiling", codexFixtureStart + genericStart + genericResult(harness.MaxProgressLineBytes) + codexFixtureComplete,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, p, p, x, harness.EventMalformed}},
		{"oversized final answer", codexFixtureStart + tool + oversizedAnswer + codexFixtureComplete,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, p, p, o, x, harness.EventResult}},
		{"oversized turn result", codexFixtureStart + answer + padded,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, p, p, x}},
		{"identity beyond the classified prefix", codexFixtureStart + lateID + codexFixtureComplete,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, p, x, harness.EventResult}},
		{"unclassifiable member order", codexFixtureStart + reordered + codexFixtureComplete,
			tracking.HarnessInvalidOutput, []harness.EventKind{p, p, x, harness.EventResult}},
		{"progress beyond the absolute ceiling", codexFixtureStart + codexCommandItem("item.completed", "cmd", "completed", harness.MaxProgressLineBytes) +
			answer + codexFixtureComplete, tracking.HarnessInvalidOutput, []harness.EventKind{p, p, x, p, harness.EventResult}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := f.run(t, tc.name)
			_, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			// Large records exceed a single argv string on Linux, so the
			// synthetic harness replays them from a private file.
			stream := filepath.Join(t.TempDir(), "stdout")
			resourceOK(t, os.WriteFile(stream, []byte(tc.output), 0600))
			adapter := codexFixture(t, "/bin/cat >/dev/null\n/bin/cat "+codexShellLiteral(stream)+"\n")
			invocation, err := adapter.Invocation(harness.CodexRequest{Prompt: "inspect", Timeout: 5 * time.Second})
			resourceOK(t, err)
			got, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, invocation, nil)
			resourceOK(t, err)
			completion := got.Completion
			if completion == nil || completion.Outcome != tc.outcome || !reflect.DeepEqual(completion.Observations, tc.observed) ||
				(completion.Result != nil) != (tc.outcome == tracking.HarnessSucceeded) || completion.Stdout.Truncated {
				t.Fatalf("unexpected completion %+v", completion)
			}
			artifacts, err := tracking.OpenArtifacts(f.local, f.data)
			resourceOK(t, err)
			if raw := readHarnessArtifact(t, artifacts, run, completion.Stdout.Artifact); raw != tc.output {
				t.Fatalf("stdout artifact changed: %d bytes, want %d", len(raw), len(tc.output))
			}
		})
	}
}

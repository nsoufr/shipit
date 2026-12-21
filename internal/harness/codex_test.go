package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const codexHelpFixture = `Usage: codex exec [OPTIONS] [PROMPT]
  [PROMPT] Instructions are read from stdin when - is passed.
  -m, --model <MODEL>       Model selection
  -s, --sandbox <SANDBOX_MODE>
          [possible values: read-only, workspace-write, danger-full-access]
      --color <COLOR>
          [possible values: always, never, auto]
      --json                Print events to stdout as JSONL
`

func writeCodexTestExecutable(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func codexProbeScript(version, help string) string {
	return `test -z "${OPENAI_API_KEY-}"
case "$*" in
    "--version")
        printf '%s\n' '` + version + `'
        ;;
    "exec --help")
        /bin/cat <<'CODEX_HELP'
` + help + `CODEX_HELP
        ;;
    *) exit 55 ;;
esac
`
}

func TestCodexDiscoveryAndInvocation(t *testing.T) {
	dir := t.TempDir()
	path := writeCodexTestExecutable(t, dir, "codex", codexProbeScript("codex-cli 0.174.0", codexHelpFixture))
	t.Setenv("OPENAI_API_KEY", "synthetic parent secret")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	codex, err := DiscoverCodex(t.Context(), "")
	if err != nil || codex.Version != "0.174.0" {
		t.Fatalf("discovery gave version %q, error %v", codex.Version, err)
	}
	const prompt = "plan line 1\n--model override ; $(literal)\n"
	const model = "-literal model; $custom"
	req := CodexRequest{Prompt: prompt, Model: model, Access: CodexWorkspaceWrite, Timeout: time.Second, SensitiveValues: []string{"fixture secret"}}
	invocation, err := codex.Invocation(req)
	if err != nil {
		t.Fatal(err)
	}
	if invocation.Adapter != "codex" || invocation.Executable != path || invocation.Stdin != prompt || invocation.Timeout != time.Second || !invocation.Valid() {
		t.Fatalf("unexpected invocation %s %s (valid=%v)", invocation.Adapter, invocation.Executable, invocation.Valid())
	}
	want := []string{"exec", "--json", "--color=never", "--sandbox=workspace-write", "--model=" + model, "-"}
	if !slices.Equal(invocation.Args, want) {
		t.Fatalf("got arguments %q, want %q", invocation.Args, want)
	}
	for _, key := range []string{"HOME", "CODEX_HOME", "PATH"} {
		if value, ok := os.LookupEnv(key); ok && !slices.Contains(invocation.Env, key+"="+value) {
			t.Fatalf("did not preserve native %s", key)
		}
	}
	for _, variable := range invocation.Env {
		if strings.Contains(variable, "synthetic parent secret") || strings.Contains(variable, prompt) {
			t.Fatal("invocation forwarded private input to its environment")
		}
	}
	req.SensitiveValues[0] = "changed by caller"
	if !slices.Equal(invocation.SensitiveValues, []string{"fixture secret"}) {
		t.Fatal("invocation did not preserve the configured sensitive literal")
	}

	explicit, err := DiscoverCodex(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	invocation, err = explicit.Invocation(CodexRequest{Prompt: "check", Timeout: time.Second})
	want = []string{"exec", "--json", "--color=never", "--sandbox=read-only", "-"}
	if err != nil || invocation.Executable != path || !slices.Equal(invocation.Args, want) {
		t.Fatalf("default explicit invocation args %q, error %v", invocation.Args, err)
	}
	invocation.Env[0] = "WRONG=value"
	again, err := explicit.Invocation(CodexRequest{Prompt: strings.Repeat("p", MaxStdinBytes), Access: CodexReadOnly, Timeout: time.Second})
	if err != nil || len(again.Stdin) != MaxStdinBytes || slices.Contains(again.Env, "WRONG=value") {
		t.Fatalf("independent invocation lost its environment or bounded prompt: %v", err)
	}
}

func TestCodexUnavailableAndIncompatible(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, path := range []string{"", "codex", filepath.Join(t.TempDir(), "missing"), t.TempDir()} {
		if _, err := DiscoverCodex(t.Context(), path); !errors.Is(err, ErrCodexUnavailable) {
			t.Errorf("path %q should be unavailable: %v", path, err)
		}
	}

	unusable := writeCodexTestExecutable(t, t.TempDir(), "codex", "")
	if err := os.WriteFile(unusable, []byte("#!/missing/shipit-codex-fixture-interpreter\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverCodex(t.Context(), unusable); !errors.Is(err, ErrCodexUnavailable) {
		t.Fatalf("unstartable executable should be unavailable: %v", err)
	}
	for _, tc := range []struct {
		name, body string
	}{
		{"bad version", codexProbeScript("this-is-a-foreign-cli", codexHelpFixture)},
		{"version exit", "printf fixture-probe-secret >&2\nexit 7\n"},
		{"help exit", "if [ \"$1\" = --version ]; then printf 'codex-cli 0.174.0\\n'; else printf fixture-probe-secret >&2; exit 7; fi\n"},
		{"missing option", codexProbeScript("codex-cli 0.174.0", strings.Replace(codexHelpFixture, "--json", "--not-json", 1))},
		{"missing access mode", codexProbeScript("codex-cli 0.174.0", strings.Replace(codexHelpFixture, "workspace-write", "other", 1))},
		{"missing stdin", codexProbeScript("codex-cli 0.174.0", strings.Replace(codexHelpFixture, "read from stdin", "only taken from argv", 1))},
		{"excessive output", strings.Replace(codexProbeScript("codex-cli 0.174.0", codexHelpFixture), "    \"--version\")\n", "    \"--version\")\n        /usr/bin/head -c 200000 /dev/zero | /usr/bin/tr '\\000' ' '\n", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCodexTestExecutable(t, t.TempDir(), "codex fixture", tc.body)
			if _, err := DiscoverCodex(t.Context(), path); !errors.Is(err, ErrCodexIncompatible) || strings.Contains(err.Error(), "fixture-probe-secret") {
				t.Fatalf("expected sanitized incompatibility, got %v", err)
			}
		})
	}
	path := writeCodexTestExecutable(t, t.TempDir(), "codex", "while :; do :; done\n")
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := DiscoverCodex(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled discovery hid caller deadline: %v", err)
	}
}

func TestCodexRejectsInvalidRequest(t *testing.T) {
	codex := Codex{path: "/trusted/codex"}
	for _, req := range []CodexRequest{
		{Prompt: " \n ", Timeout: time.Second},
		{Prompt: strings.Repeat("p", MaxStdinBytes+1), Timeout: time.Second},
		{Prompt: "invalid\x00prompt", Timeout: time.Second},
		{Prompt: "invalid\xffUTF-8", Timeout: time.Second},
		{Prompt: "prompt", Model: "bad\x00model", Timeout: time.Second},
		{Prompt: "prompt", Timeout: 0},
		{Prompt: "prompt", Access: "full", Timeout: time.Second},
		{Prompt: "prompt", Timeout: time.Second, SensitiveValues: []string{""}},
	} {
		if _, err := codex.Invocation(req); !errors.Is(err, ErrCodexInvocation) {
			t.Errorf("accepted invalid Codex request: %v", err)
		}
	}
	if _, err := (Codex{}).Invocation(CodexRequest{Prompt: "check", Timeout: time.Second}); !errors.Is(err, ErrCodexUnavailable) {
		t.Fatalf("invocation without discovery gave %v", err)
	}
}

func TestCodexDiscoveryRequiresChoicesOnTheirOwnOption(t *testing.T) {
	const approval = "      --ask-for-approval <POLICY>\n          [possible values: never, on-request]\n"
	const otherModes = "      --external-policy <POLICY>\n          [possible values: read-only, workspace-write]\n"
	for _, tc := range []struct {
		name, help string
		compatible bool
	}{
		{"unrelated never", strings.Replace(codexHelpFixture, "always, never, auto", "always, auto", 1) + approval, false},
		{"unrelated sandbox modes", strings.Replace(codexHelpFixture, "read-only, workspace-write, danger-full-access", "danger-full-access", 1) + otherModes, false},
		{"choice substring", strings.Replace(codexHelpFixture, "never", "never-other", 1), false},
		{"description without choices", strings.Replace(codexHelpFixture, "[possible values: always, never, auto]", "Color defaults to never", 1), false},
		{"default and wrapped choices", strings.Replace(codexHelpFixture, "[possible values: always, never, auto]", "Specifies color output\n\n          [default: auto]\n          [possible values: always,\n            never, auto]", 1) + approval, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCodexTestExecutable(t, t.TempDir(), "codex", codexProbeScript("codex-cli 0.174.0", tc.help))
			_, err := DiscoverCodex(t.Context(), path)
			if tc.compatible && err != nil || !tc.compatible && !errors.Is(err, ErrCodexIncompatible) {
				t.Fatalf("expected compatible=%v, got %v", tc.compatible, err)
			}
		})
	}
}

const codexThreadA = "0199a213-81c0-7800-8aa1-bbab2a035a53"
const codexThreadB = "0199a213-81c0-7800-8aa1-bbab2a035a54"
const codexTurnStart = `{"type":"turn.started"}`
const codexTurnComplete = `{"type":"turn.completed","usage":{"input_tokens":31,"cached_input_tokens":0,"output_tokens":7,"reasoning_output_tokens":1}}`
const codexTurnFail = `{"type":"turn.failed","error":{"message":"fixture provider failure"}}`
const codexCommandStart = `{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"","exit_code":null,"status":"in_progress"}}`
const codexCommandDone = `{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"ls","aggregated_output":"fixture","exit_code":3,"status":"failed"}}`
const codexMessage = `{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"APPROVED. Release the plan."}}`
const codexWarning = `{"type":"item.completed","item":{"id":"item_3","type":"error","message":"native configuration warning"}}`
const codexReroute = `{"type":"item.completed","item":{"id":"item_4","type":"error","message":"model rerouted: configured -> other (Policy)"}}`
const codexDropped = `{"type":"item.completed","item":{"id":"item_4","type":"error","message":"in-process app-server event stream lagged; dropped 4 events"}}`
const codexStreamError = `{"type":"error","message":"stream reported an error"}`

func codexStart(thread string) string {
	return `{"type":"thread.started","thread_id":"` + thread + `"}`
}

func testCodexDecoder(t *testing.T) func([]byte) Event {
	t.Helper()
	invocation, err := (Codex{path: "/trusted/codex"}).Invocation(CodexRequest{Prompt: "check", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return invocation.Decode
}

func TestCodexDecoderSeparatesConcurrentInvocations(t *testing.T) {
	var wg sync.WaitGroup
	started, proceed := make(chan struct{}, 2), make(chan struct{})
	for _, id := range []string{codexThreadA, codexThreadB} {
		decode := testCodexDecoder(t)
		wg.Go(func() {
			for _, record := range []string{codexStart(id), codexWarning, codexTurnStart} {
				if got := decode([]byte(record)); got.Kind != EventProgress {
					t.Errorf("progress yielded %+v", got)
				}
			}
			started <- struct{}{}
			<-proceed
			for _, record := range []string{codexCommandStart, codexCommandDone, codexMessage} {
				if got := decode([]byte(record)); got.Kind != EventProgress || got.Result != nil {
					t.Errorf("progress yielded %+v", got)
				}
			}
			got := decode([]byte(strings.TrimSuffix(codexTurnComplete, "}}") + `,"cache_write_input_tokens":0}}`))
			want := Event{Kind: EventResult, Result: &Result{Status: ResultSuccess, Continuation: Continuation{SessionID: id}}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("completion %+v (result %+v), want %+v", got, got.Result, *want.Result)
			}
		})
	}
	<-started
	<-started
	close(proceed)
	wg.Wait()
}

func TestCodexDecoderRejectsMalformedAndConflictingEvents(t *testing.T) {
	prefix := []string{codexStart(codexThreadA), codexTurnStart}
	for _, tc := range []struct {
		name   string
		before []string
		record string
	}{
		{"invalid JSON", prefix, `{"type":`},
		{"invalid envelope", prefix, `null`},
		{"duplicate type", prefix, `{"type":"error","type":"turn.completed","usage":{}}`},
		{"unknown event", prefix, `{"type":"future.feature"}`},
		{"terminal without session", nil, codexTurnComplete},
		{"missing thread", nil, `{"type":"thread.started"}`},
		{"invalid thread", nil, codexStart("not an id")},
		{"duplicate thread", prefix, codexStart(codexThreadA)},
		{"conflicting thread", prefix, codexStart(codexThreadB)},
		{"turn ordering", nil, codexTurnStart},
		{"turn duplicate", prefix, codexTurnStart},
		{"conflicting terminal identity", prefix, strings.TrimSuffix(codexTurnComplete, "}") + `,"thread_id":"` + codexThreadB + `"}`},
		{"warning without session", nil, codexWarning},
		{"item before turn", prefix[:1], codexMessage},
		{"item missing id", prefix, `{"type":"item.completed","item":{"type":"agent_message","text":"data"}}`},
		{"item unknown type", prefix, `{"type":"item.completed","item":{"type":"unknown","id":"item_2"}}`},
		{"item missing text", prefix, `{"type":"item.completed","item":{"type":"agent_message","id":"item_2"}}`},
		{"item missing error message", prefix, `{"type":"item.completed","item":{"type":"error","id":"item_2"}}`},
		{"item wrong value", prefix, `{"type":"item.completed","item":{"type":"agent_message","id":"item_2","text":77}}`},
		{"item updated without start", prefix, strings.Replace(codexCommandStart, "item.started", "item.updated", 1)},
		{"item conflicting kind", append(slices.Clone(prefix), codexCommandStart), strings.Replace(codexMessage, "item_2", "item_1", 1)},
		{"item duplicate started", append(slices.Clone(prefix), codexCommandStart), codexCommandStart},
		{"item duplicate completed", append(slices.Clone(prefix), codexMessage), codexMessage},
		{"completed command still running", prefix, strings.Replace(codexCommandDone, `"failed"`, `"in_progress"`, 1)},
		{"completed command has no status", prefix, strings.Replace(codexCommandDone, `,"status":"failed"`, ``, 1)},
		{"completed command has unknown status", prefix, strings.Replace(codexCommandDone, `"failed"`, `"canceled"`, 1)},
		{"completed file change has object status", prefix, `{"type":"item.completed","item":{"id":"item_1","type":"file_change","changes":[],"status":{}}}`},
		{"started command already terminal", prefix, strings.Replace(codexCommandStart, `"in_progress"`, `"completed"`, 1)},
		{"update already terminal", append(slices.Clone(prefix), codexCommandStart), strings.Replace(codexCommandDone, "item.completed", "item.updated", 1)},
		{"MCP tool has null status", prefix, `{"type":"item.completed","item":{"id":"item_1","type":"mcp_tool_call","status":null}}`},
		{"collaboration tool has command-only status", prefix, `{"type":"item.completed","item":{"id":"item_1","type":"collab_tool_call","status":"declined"}}`},
		{"unfinished item", append(slices.Clone(prefix), codexCommandStart), codexTurnComplete},
		{"malformed error", prefix, `{"type":"error","message":87}`},
		{"malformed failed", prefix, `{"type":"turn.failed","error":{"message":5}}`},
		{"malformed usage", prefix, `{"type":"turn.completed","usage":{}}`},
		{"missing usage", prefix, `{"type":"turn.completed"}`},
		{"negative usage", prefix, strings.Replace(codexTurnComplete, ":31", ":-1", 1)},
		{"error conflicts with success", append(slices.Clone(prefix), codexStreamError), codexTurnComplete},
		{"dropped provider events conflict with success", append(slices.Clone(prefix), codexDropped), codexTurnComplete},
		{"model reroute conflicts with success", append(slices.Clone(prefix), codexReroute), codexTurnComplete},
		{"trailing progress", append(slices.Clone(prefix), codexTurnComplete), codexMessage},
		{"trailing terminal", append(slices.Clone(prefix), codexTurnFail), codexTurnComplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode := testCodexDecoder(t)
			for _, record := range tc.before {
				if got := decode([]byte(record)); got.Kind != EventProgress && got.Kind != EventResult {
					t.Fatalf("unexpected malformed fixture record %s: %+v", record, got)
				}
			}
			if got := decode([]byte(tc.record)); got.Kind != EventMalformed || got.Result != nil {
				t.Fatalf("accepted conflicting record as %+v", got)
			}
			if got := decode([]byte(codexTurnComplete)); got.Result != nil {
				t.Fatalf("invalid stream recovered a result: %+v", got)
			}
		})
	}
}

func TestCodexDecoderAcceptsToolLifecycleAndKeepsNestedPayloadOpaque(t *testing.T) {
	decode := testCodexDecoder(t)
	for _, record := range []string{
		codexStart(codexThreadA), codexWarning, codexTurnStart,
		codexCommandStart,
		strings.Replace(codexCommandStart, "item.started", "item.updated", 1),
		strings.Replace(codexCommandDone, `"failed"`, `"declined"`, 1),
		`{"type":"item.completed","item":{"id":"patch","type":"file_change","status":"failed","changes":[]}}`,
		`{"type":"item.started","item":{"id":"call","type":"mcp_tool_call","status":"in_progress","arguments":{"status":{"nested":true}}}}`,
		`{"type":"item.completed","item":{"id":"call","type":"mcp_tool_call","status":"completed","result":{"structured_content":{"status":"custom"}}}}`,
		`{"type":"item.completed","item":{"id":"collab","type":"collab_tool_call","status":"failed","agents_states":{"peer":{"status":"not_found"}}}}`,
		`{"type":"item.completed","item":{"id":"search","type":"web_search","results":[{"status":false}]}}`,
	} {
		if got := decode([]byte(record)); got.Kind != EventProgress || got.Result != nil {
			t.Fatalf("record %s yielded %+v", record, got)
		}
	}
	want := Event{Kind: EventResult, Result: &Result{Status: ResultSuccess, Continuation: Continuation{SessionID: codexThreadA}}}
	if got := decode([]byte(codexTurnComplete)); !reflect.DeepEqual(got, want) {
		t.Fatalf("expected successful turn after terminal tool items, got %+v", got)
	}
}

func TestCodexDecoderAcceptsFailureAndItemUpdates(t *testing.T) {
	decode := testCodexDecoder(t)
	for _, record := range []string{
		codexStart(codexThreadA),
		codexTurnStart,
		`{"type":"item.started","item":{"id":"item_1","type":"todo_list","items":[{"text":"inspect","completed":false}]}}`,
		`{"type":"item.updated","item":{"id":"item_1","type":"todo_list","items":[{"text":"inspect","completed":true}]}}`,
		codexStreamError,
	} {
		if got := decode([]byte(record)); got.Kind != EventProgress || got.Result != nil {
			t.Fatalf("record %s yielded %+v", record, got)
		}
	}
	want := Event{Kind: EventResult, Result: &Result{Status: ResultFailure, Continuation: Continuation{SessionID: codexThreadA}}}
	if got := decode([]byte(codexTurnFail)); !reflect.DeepEqual(got, want) {
		t.Fatalf("failure yielded %+v", got)
	}
}

func TestCodexEnvironmentSelectsOnlyNativeLocationAndRuntimeKeys(t *testing.T) {
	native := []string{
		"HOME=/native fixture", "CODEX_HOME=/native fixture/state", "PATH=/fixture/bin:/usr/bin",
		"XDG_RUNTIME_DIR=/runtime", "XDG_CONFIG_HOME=/config", "LANG=en_US.UTF-8",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/fixture/keyring",
	}
	input := slices.Concat(native, []string{
		"OPENAI_API_KEY=synthetic", "CODEX_API_KEY=synthetic", "CUSTOM_PROVIDER_SECRET=synthetic",
		"OPENAI_BASE_URL=https://example.invalid", "LD_PRELOAD=/untrusted", "PWD=/unowned",
	})
	if got := nativeCLIEnvironment(input, "CODEX_HOME"); !slices.Equal(got, native) {
		t.Fatal("environment selection changed native settings or forwarded unowned inputs")
	}
}

func TestInvocationRejectsInputBeyondStdinLimit(t *testing.T) {
	invocation := Invocation{
		Adapter: "synthetic", Executable: "/fixture/synthetic", Decode: DecodeJSONEvent,
		Timeout: time.Second, Stdin: strings.Repeat("x", MaxStdinBytes),
	}
	if !invocation.Valid() {
		t.Fatal("runner rejected stdin at its limit")
	}
	invocation.Stdin += "x"
	if invocation.Valid() {
		t.Fatal("runner accepted stdin beyond its limit")
	}
}

func TestCodexDecoderAcceptsGenericToolLifecycle(t *testing.T) {
	decode := testCodexDecoder(t)
	for _, record := range []string{
		codexStart(codexThreadA), codexTurnStart,
		`{"type":"item.started","item":{"id":"item_1","type":"tool_call","tool":"apply_patch"}}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"tool_call","tool":"apply_patch"}}`,
		`{"type":"item.started","item":{"id":"item_2","type":"tool_call","tool":"multi_tool_use.parallel"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"tool_call","tool":"multi_tool_use.parallel"}}`,
	} {
		if got := decode([]byte(record)); got.Kind != EventProgress || got.Result != nil {
			t.Fatalf("progress %s yielded %+v", record, got)
		}
	}
	if got := decode([]byte(codexTurnComplete)); got.Kind != EventResult || got.Result.Continuation.SessionID != codexThreadA {
		t.Fatalf("terminal continuation: %+v", got)
	}
}

func TestCodexDecoderRejectsMalformedGenericToolLifecycle(t *testing.T) {
	start := `{"type":"item.started","item":{"id":"item_1","type":"tool_call","tool":"apply_patch"}}`
	done := strings.Replace(start, "item.started", "item.completed", 1)
	for _, tc := range []struct {
		name   string
		before []string
		bad    string
	}{
		{"missing tool", nil, strings.Replace(start, `,"tool":"apply_patch"`, "", 1)},
		{"empty tool", nil, strings.Replace(start, `"apply_patch"`, `""`, 1)},
		{"numeric tool", nil, strings.Replace(start, `"apply_patch"`, "4", 1)},
		{"status", nil, strings.Replace(start, `"tool":`, `"status":null,"tool":`, 1)},
		{"orphan completion", nil, done},
		{"duplicate start", []string{start}, start},
		{"changed tool", []string{start}, strings.Replace(done, "apply_patch", "different", 1)},
		{"unexpected update", []string{start}, strings.Replace(done, "item.completed", "item.updated", 1)},
		{"duplicate completion", []string{start, done}, done},
		{"missing completion", []string{start}, codexTurnComplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode := testCodexDecoder(t)
			for _, record := range append([]string{codexStart(codexThreadA), codexTurnStart}, tc.before...) {
				if got := decode([]byte(record)); got.Kind != EventProgress {
					t.Fatalf("progress %s yielded %+v", record, got)
				}
			}
			if got := decode([]byte(tc.bad)); got.Kind != EventMalformed || got.Result != nil {
				t.Fatalf("invalid lifecycle accepted: %+v", got)
			}
			if got := decode([]byte(codexTurnComplete)); got.Kind != EventMalformed || got.Result != nil {
				t.Fatalf("invalid stream recovered: %+v", got)
			}
		})
	}
}

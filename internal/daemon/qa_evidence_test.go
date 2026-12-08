package daemon

import (
	"strings"
	"testing"
)

func TestQANativeReceiptRequiresLiteralSubjectAndCompleteOutput(t *testing.T) {
	const cwd = "/fixture/path with an 'apostrophe'"
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	command := "make check VALUE='literal case'"
	wrapper := qaWrappedCommand(command, cwd, head)
	adjacent := "'" + strings.ReplaceAll(wrapper, "'", "'\"'\"'") + "'"
	escaped := "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "$", "\\$", "`", "\\"+"`").Replace(wrapper) + "\""

	for _, tc := range []struct {
		adapter, reported string
		accepted          bool
	}{
		{"codex", wrapper, true},
		{"codex", "/bin/bash -lc " + qaShellQuote(wrapper), true},
		{"codex", "/bin/bash -lc " + adjacent, true},
		{"codex", "/bin/bash -lc cd" + strings.Replace(adjacent, "'cd", "'", 1), true},
		{"codex", "/bin/bash -lc " + escaped + "\\", false},
		{"codex", "/bin/bash -lc " + strings.Replace(escaped, "\\$", "\\q", 1), false},
		{"codex", "/bin/zsh -c " + escaped, true},
		{"codex", "/bin/bash -lc " + adjacent + " echo fake", false},
		{"codex", "/bin/bash -lc " + strings.Replace(escaped, "\\$", "$", 1), false},
		{"codex", "/bin/bash -lc " + strings.TrimSuffix(adjacent, "'"), false},
		{"codex", "/bin/bash -lc " + strings.TrimSuffix(escaped, "\""), false},
		{"claude", wrapper, true},
		{"claude", "/bin/bash -lc " + qaShellQuote(wrapper), false},
		{"codex", "printf a receipt for " + command, false},
		{"codex", qaWrappedCommand(command, "/other", head), false},
		{"codex", qaWrappedCommand(command, cwd, strings.Repeat("b", 40)), false},
		{"codex", qaWrappedCommand("make other", cwd, head), false},
	} {
		if got := validQACommand(tc.reported, tc.adapter, command, cwd, head); got != tc.accepted {
			t.Fatalf("%s command %q accepted=%t, want %t", tc.adapter, tc.reported, got, tc.accepted)
		}
	}
	payload := "abc" + qaReceiptEnd + " def"
	exit, size, ok := qaReceiptExit("SHIPIT_QA_BEGIN 7 22\n" + payload + qaReceiptEnd)
	if !ok || exit != 7 || size != len(payload) {
		t.Fatalf("inner delimiter disturbed byte-counted receipt: length=%d got=%d,%d,%t", len(payload), exit, size, ok)
	}
	for _, output := range []string{
		"SHIPIT_QA_BEGIN 0 1\n" + qaReceiptEnd,
		"SHIPIT_QA_BEGIN 0 0\n" + qaReceiptEnd + "garbage",
		"SHIPIT_QA_BEGIN 0 0\n",
		"SHIPIT_QA_BEGIN 0 00\n" + qaReceiptEnd,
		"SHIPIT_QA_BEGIN 256 0\n" + qaReceiptEnd,
		"SHIPIT_QA_BEGIN 0 -1\n" + qaReceiptEnd,
	} {
		if _, _, accepted := qaReceiptExit(output); accepted {
			t.Fatalf("invalid receipt accepted: %q", output)
		}
	}
}

func TestQANativeReceiptsClaudeAndCodexBoundaries(t *testing.T) {
	output := qaReceiptStart + "0 0\n" + qaReceiptEnd
	call := func(role string, parent any, blocks []any, details any) string {
		data := map[string]any{"type": role, "parent_tool_use_id": parent,
			"message": map[string]any{"role": role, "content": blocks}}
		if details != nil {
			data["tool_use_result"] = details
		}
		return qaJSON(t, data) + "\n"
	}
	request := func(name string, bg bool, parent any) string {
		return call("assistant", parent, []any{map[string]any{"type": "tool_use", "name": name, "id": "id",
			"input": map[string]any{"command": "command", "run_in_background": bg}}}, nil)
	}
	reply := func(content, details any, failed bool, parent any) string {
		return call("user", parent, []any{map[string]any{"type": "tool_result", "tool_use_id": "id", "content": content, "is_error": failed}}, details)
	}
	good := request("Bash", false, nil)
	for _, scenario := range []struct {
		name, trace string
		valid       bool
	}{
		{"string result", good + reply(output, nil, false, nil), true},
		{"text block and structured stdout", good + reply([]any{map[string]any{"type": "text", "text": output}}, map[string]any{"stdout": output}, false, nil), true},
		{"malformed content", good + reply(17, nil, false, nil), false},
		{"error result", good + reply(output, nil, true, nil), false},
		{"structured interruption", good + reply(output, map[string]any{"stdout": output, "interrupted": true}, false, nil), false},
		{"structured timeout", good + reply(output, map[string]any{"stdout": output, "timedOutAfterMs": 500}, false, nil), false},
		{"structured background", good + reply(output, map[string]any{"stdout": output, "backgroundTaskId": "task"}, false, nil), false},
		{"external output", good + reply(output, map[string]any{"stdout": output, "persistedOutputPath": "/outside"}, false, nil), false},
		{"stdout mismatch", good + reply(output, map[string]any{"stdout": "other"}, false, nil), false},
		{"background call", request("Bash", true, nil) + reply(output, nil, false, nil), false},
		{"non Bash call", request("Read", false, nil) + reply(output, nil, false, nil), false},
		{"duplicate call", good + good + reply(output, nil, false, nil), false},
		{"duplicate result", good + reply(output, nil, false, nil) + reply(output, nil, false, nil), false},
		{"nested call", request("Bash", false, "parent") + reply(output, nil, false, nil), false},
		{"nested result", good + reply(output, nil, false, "parent"), false},
		{"missing call", reply(output, nil, false, nil), false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			receipts, _ := qaToolReceipts([]byte(scenario.trace), "claude")
			got := receipts["id"]
			if scenario.valid && got != (qaToolReceipt{Command: "command", Output: output}) ||
				!scenario.valid && got != (qaToolReceipt{}) {
				t.Fatalf("unexpected tool receipt: %+v", got)
			}
		})
	}
	codex := func(status string, exit any, out any) string {
		return qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{"type": "command_execution", "id": "id",
			"status": status, "exit_code": exit, "aggregated_output": out, "command": "command"}}) + "\n"
	}
	for _, trace := range []string{
		codex("failed", 7, output), codex("completed", nil, output), codex("completed", 0, nil),
		codex("completed", 0, output) + codex("completed", 0, output),
	} {
		receipts, _ := qaToolReceipts([]byte(trace), "codex")
		if got := receipts["id"]; got != (qaToolReceipt{}) {
			t.Fatalf("ambiguous or incomplete Codex receipt accepted: %+v", got)
		}
	}
}

func TestQACodexCompleteProgressReceiptsMustAgree(t *testing.T) {
	output := qaReceiptStart + "3 3\nabc" + qaReceiptEnd
	conflict := qaReceiptStart + "3 3\nxyz" + qaReceiptEnd
	frame := func(kind, id, status string, exit any, output string) string {
		return qaJSON(t, map[string]any{"type": kind, "item": map[string]any{
			"type": "command_execution", "id": id, "command": "command",
			"status": status, "exit_code": exit, "aggregated_output": output,
		}}) + "\n"
	}
	update := func(id, output string) string {
		return frame("item.updated", id, "in_progress", nil, output)
	}
	completed := frame("item.completed", "id", "completed", 0, output)
	for _, scenario := range []struct {
		name, trace string
		valid       bool
	}{
		{"identical complete progress", update("id", output) + completed, true},
		{"different same-length payload", update("id", conflict) + completed, false},
		{"matching update cannot erase conflict", update("id", conflict) + update("id", output) + completed, false},
		{"conflicting start", frame("item.started", "id", "in_progress", nil, conflict) + completed, false},
		{"conflicting retained output after completion", completed + update("id", conflict), false},
		{"different execution", update("other", conflict) + completed, true},
		{"incomplete terminal despite complete progress", update("id", output) + frame("item.completed", "id", "completed", 0, ""), false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			receipts, _ := qaToolReceipts([]byte(scenario.trace), "codex")
			got := receipts["id"]
			want := qaToolReceipt{}
			if scenario.valid {
				want = qaToolReceipt{Command: "command", Output: output}
			}
			if got != want {
				t.Fatalf("unexpected tool receipt: got %+v, want %+v", got, want)
			}
		})
	}
}

func TestQAReportRejectsUnboundedMissingOrConflictingData(t *testing.T) {
	head := strings.Repeat("a", 40)
	good := qaJSON(t, qaReport{Head: head, Checks: []qaCheck{{qaSource: qaSource{Path: "AGENTS.md", Line: 1}, Command: "make check", ToolID: "id"}}, Omissions: []qaOmission{}})
	parsed, err := parseQAReport(good, head)
	check(t, err)
	if parsed.Checks[0].Command != "make check" {
		t.Fatalf("check missing after parsing: %+v", parsed)
	}
	for _, value := range []string{
		strings.Repeat("x", maxQAReport+1), strings.Replace(good, head, strings.Repeat("b", 40), 1),
		strings.Replace(good, "AGENTS.md", "../elsewhere", 1), strings.Replace(good, "make check", "", 1),
		strings.Replace(good, "\"omissions\":[]", "\"omissions\":null", 1),
		strings.Replace(good, "\"omissions\":[]", "\"omissions\":[{\"reason\":\"\"}]", 1),
		strings.Replace(good, "\"omissions\":[]", "\"omissions\":[{\"path\":\"../file\",\"line\":1,\"reason\":\"missing\"}]", 1),
		"{\"head\":\"" + head + "\",\"checks\":[],\"omissions\":[]}",
		"{\"head\":\"" + head + "\",\"checks\":null,\"omissions\":[]}",
		qaJSON(t, qaReport{Head: head, Checks: append(parsed.Checks, parsed.Checks...), Omissions: []qaOmission{}}),
	} {
		_, err := parseQAReport(value, head)
		wantError(t, err, errQAEvidence)
	}
}

package harness

import (
	"strings"
	"testing"
)

func TestOversizedProgressClassifiesOnlyLeadingToolMembers(t *testing.T) {
	item := func(event, kind string) string {
		return `{"type":"` + event + `","item":{"id":"i","type":"` + kind + `","text":"`
	}
	for _, tc := range []struct {
		name, prefix string
		classify     func([]byte) bool
		want         bool
	}{
		{"codex command", item("item.completed", "command_execution"), codexOversizedProgress, true},
		{"codex reasoning update", item("item.updated", "reasoning"), codexOversizedProgress, true},
		{"codex started plan", item("item.started", "todo_list"), codexOversizedProgress, true},
		{"codex answer", item("item.completed", "agent_message"), codexOversizedProgress, false},
		{"codex error item", item("item.completed", "error"), codexOversizedProgress, false},
		{"codex unknown lifecycle", item("item.deleted", "command_execution"), codexOversizedProgress, false},
		{"codex turn", `{"type":"turn.completed","usage":{"input_tokens":1,`, codexOversizedProgress, false},
		{"codex scalar item", `{"type":"item.completed","item":"command_execution"`, codexOversizedProgress, false},
		{"codex numeric id", `{"type":"item.completed","item":{"id":7,"type":"command_execution"`, codexOversizedProgress, false},
		{"codex duplicate type", `{"type":"item.completed","type":"item.completed"`, codexOversizedProgress, false},
		{"codex cut identity", `{"type":"item.completed","item":{"id":"i","type":"command_exec`, codexOversizedProgress, false},
		{"codex array", `["type"`, codexOversizedProgress, false},
		{"claude tool result", `{"type":"user","message":{"role":"user","content":[`, claudeOversizedProgress, true},
		{"claude tool use", `{"type":"assistant","message":{`, claudeOversizedProgress, true},
		{"claude result", `{"type":"result","subtype":"success","result":"`, claudeOversizedProgress, false},
		{"claude system", `{"type":"system","subtype":"informational"`, claudeOversizedProgress, false},
		{"claude late type", `{"message":{"role":"user"},"type":"user"`, claudeOversizedProgress, false},
		{"claude padded", "{" + strings.Repeat(" ", MaxClassifyPrefixBytes), claudeOversizedProgress, false},
	} {
		if got := tc.classify([]byte(tc.prefix)); got != tc.want {
			t.Errorf("%s: got %t, want %t", tc.name, got, tc.want)
		}
	}
}

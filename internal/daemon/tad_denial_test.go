package daemon

import (
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestTADClaudeDenialMetadataMatchesForegroundUse(t *testing.T) {
	revision := strings.Repeat("a", 40)
	const cwd = "/owned"
	check := tracking.TADCheck{ID: "api", Command: "printf fixture"}
	wrapped := tadWrappedCommand(check.Command, cwd, revision)
	useFrame := func(input any) string {
		return claudeFrame(t, 1, "assistant", map[string]any{"parent_tool_use_id": nil, "message": map[string]any{
			"id": "msg_tad", "type": "message", "role": "assistant", "model": claudeFixtureModel,
			"content": []any{map[string]any{"type": "tool_use", "id": "toolu_fixture", "name": "Bash", "input": input}}}})
	}
	use := useFrame(map[string]any{"command": wrapped})
	for _, tc := range []struct {
		name  string
		input any
		valid bool
	}{
		{"omitted", nil, true},
		{"empty optional object", map[string]any{}, true},
		{"malformed input", "fixture", false},
		{"matching", map[string]any{"command": wrapped, "run_in_background": false}, true},
		{"different command", map[string]any{"command": "printf other"}, false},
		{"empty command", map[string]any{"command": ""}, false},
		{"background", map[string]any{"run_in_background": true}, false},
		{"malformed background", map[string]any{"run_in_background": "false"}, false},
		{"null command", map[string]any{"command": nil}, false},
		{"malformed command", map[string]any{"command": true}, false},
		{"null background", map[string]any{"run_in_background": nil}, false},
	} {
		for _, form := range []string{"notice", "terminal"} {
			t.Run(form+"/"+tc.name, func(t *testing.T) {
				item := map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_fixture"}
				if tc.input != nil {
					item["tool_input"] = tc.input
				}
				var denial string
				if form == "terminal" {
					denial = claudeResult(t, 2, 0, "success", map[string]any{"permission_denials": []any{item}})
				} else {
					item["subtype"] = "permission_denied"
					denial = claudeFrame(t, 2, "system", item)
				}
				_, valid := parseTADReadings(`{"checks":[{"id":"api","tool_id":"toolu_fixture"}]}`,
					use+denial, "claude", cwd, revision, []tracking.TADCheck{check})
				if valid != tc.valid {
					t.Fatalf("partial aggregate accepted = %v, want %v", valid, tc.valid)
				}
			})
		}
	}
	for _, bad := range []any{
		"malformed input",
		map[string]any{"command": false},
		map[string]any{"command": wrapped, "run_in_background": true},
		map[string]any{"command": wrapped, "run_in_background": nil},
	} {
		notice := claudeFrame(t, 2, "system", map[string]any{
			"subtype": "permission_denied", "tool_name": "Bash", "tool_use_id": "toolu_fixture",
		})
		for _, stream := range []string{useFrame(bad) + notice, use + useFrame(bad) + notice} {
			if _, valid := parseTADReadings(`{"checks":[{"id":"api","tool_id":"toolu_fixture"}]}`,
				stream, "claude", cwd, revision, []tracking.TADCheck{check}); valid {
				t.Fatalf("partial aggregate accepted malformed or reused tool use: %#v", bad)
			}
		}
	}
}

package harness

import (
	"bytes"
	"encoding/json/jsontext"
)

// leadingStrings reads the first JSON tokens of a bounded record prefix. Each
// "{" in pattern requires an object start, "*" captures any string, and any
// other entry requires that exact string. It fails when the prefix ends early,
// is invalid JSON or repeats a member name, so callers fail closed.
func leadingStrings(prefix []byte, pattern ...string) ([]string, bool) {
	decoder := jsontext.NewDecoder(bytes.NewReader(prefix))
	var captured []string
	for _, want := range pattern {
		token, err := decoder.ReadToken()
		if err != nil {
			return nil, false
		}
		switch {
		case want == "{":
			if token.Kind() != '{' {
				return nil, false
			}
		case token.Kind() != '"':
			return nil, false
		case want == "*":
			captured = append(captured, token.String())
		case token.String() != want:
			return nil, false
		}
	}
	return captured, true
}

// codexOversizedProgress accepts only item lifecycle records whose leading
// members, in Codex's emitted order, name a tool, reasoning or plan item.
// Agent messages and error items may carry or block the answer, and turn
// records carry the result, so they keep the ordinary record bound.
func codexOversizedProgress(prefix []byte) bool {
	values, ok := leadingStrings(prefix, "{", "type", "*", "item", "{", "id", "*", "type", "*")
	if !ok {
		return false
	}
	switch values[0] {
	case "item.started", "item.updated", "item.completed":
	default:
		return false
	}
	switch values[2] {
	case "command_execution", "file_change", "tool_call", "mcp_tool_call", "collab_tool_call", "web_search", "todo_list", "reasoning":
		return true
	}
	return false
}

// claudeOversizedProgress accepts conversation messages, which carry tool
// calls and tool results. The result frame and system records keep the
// ordinary record bound.
func claudeOversizedProgress(prefix []byte) bool {
	values, ok := leadingStrings(prefix, "{", "type", "*")
	return ok && (values[0] == "assistant" || values[0] == "user")
}

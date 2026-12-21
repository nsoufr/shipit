package harness

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"regexp"
	"strings"
)

var cliUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type codexDecoder struct {
	session       string
	turnStarted   bool
	closed        bool
	blocksSuccess bool
	items         map[string]codexItemState
	pending       int
}

type codexItemState struct {
	kind     string
	tool     string
	finished bool
}

func (d *codexDecoder) decode(line []byte) Event {
	if !d.closed {
		if event := d.observe(line); event.Kind != EventMalformed {
			return event
		}
	}
	// A bad record poisons the attempt. Later output cannot repair the stream.
	d.closed = true
	return Event{Kind: EventMalformed}
}

func (d *codexDecoder) observe(line []byte) Event {
	var record map[string]jsontext.Value
	var kind string
	if json.Unmarshal(line, &record) != nil || len(record) > 2 ||
		json.Unmarshal(record["type"], &kind) != nil {
		return Event{Kind: EventMalformed}
	}
	switch kind {
	case "thread.started":
		var id string
		if d.session != "" || json.Unmarshal(record["thread_id"], &id) != nil || !cliUUID.MatchString(id) {
			return Event{Kind: EventMalformed}
		}
		d.session = id
	case "turn.started":
		if d.session == "" || d.turnStarted || len(record) != 1 {
			return Event{Kind: EventMalformed}
		}
		d.turnStarted = true
	case "item.started", "item.updated", "item.completed":
		if d.session == "" || !d.observeItem(kind, record["item"]) {
			return Event{Kind: EventMalformed}
		}
	case "error":
		var message *string
		if !d.turnStarted || json.Unmarshal(record["message"], &message) != nil || message == nil {
			return Event{Kind: EventMalformed}
		}
		d.blocksSuccess = true
	case "turn.completed":
		if !d.turnStarted || d.blocksSuccess || d.pending != 0 || !validCodexUsage(record["usage"]) {
			return Event{Kind: EventMalformed}
		}
		return d.finish(ResultSuccess)
	case "turn.failed":
		var failure struct {
			Message *string `json:"message"`
		}
		if !d.turnStarted || json.Unmarshal(record["error"], &failure, json.RejectUnknownMembers(true)) != nil || failure.Message == nil {
			return Event{Kind: EventMalformed}
		}
		return d.finish(ResultFailure)
	default:
		// The generic synthetic adapter permits unknown observation types.
		// Codex has a strict lifecycle and treats an unknown record as invalid.
		return Event{Kind: EventMalformed}
	}
	return Event{Kind: EventProgress}
}

func (d *codexDecoder) finish(status ResultStatus) Event {
	d.closed = true
	return Event{Kind: EventResult, Result: &Result{
		Status: status, Continuation: Continuation{SessionID: d.session},
	}}
}

func validCodexUsage(raw jsontext.Value) bool {
	var usage map[string]*int64
	if json.Unmarshal(raw, &usage) != nil || (len(usage) != 4 && len(usage) != 5) {
		return false
	}
	for _, key := range []string{"input_tokens", "cached_input_tokens", "output_tokens", "reasoning_output_tokens"} {
		if n := usage[key]; n == nil || *n < 0 {
			return false
		}
	}
	if len(usage) == 5 {
		n := usage["cache_write_input_tokens"]
		return n != nil && *n >= 0
	}
	return true
}

func (d *codexDecoder) observeItem(kind string, raw jsontext.Value) bool {
	var item struct {
		ID      string         `json:"id"`
		Type    string         `json:"type"`
		Text    *string        `json:"text"`
		Tool    jsontext.Value `json:"tool"`
		Message *string        `json:"message"`
		Status  jsontext.Value `json:"status"`
	}
	if json.Unmarshal(raw, &item) != nil || item.ID == "" || !validOpaque(item.ID, 128) {
		return false
	}
	// Codex can emit configuration warnings before starting the turn.
	if !d.turnStarted && (kind != "item.completed" || item.Type != "error") {
		return false
	}
	var tool string
	switch item.Type {
	case "agent_message", "reasoning":
		if item.Text == nil {
			return false
		}
	case "error":
		if item.Message == nil {
			return false
		}
		// Codex uses this item shape for reroutes and stream-lag notices.
		d.blocksSuccess = d.blocksSuccess || strings.HasPrefix(*item.Message, "model rerouted: ") ||
			strings.HasPrefix(*item.Message, "in-process app-server event stream lagged; dropped ")
	case "command_execution", "file_change", "mcp_tool_call", "collab_tool_call":
		if !validCodexItemStatus(kind, item.Type, item.Status) {
			return false
		}
	case "tool_call":
		// Codex emits a status-less record for these calls. The event
		// kind is the lifecycle, and both ends must name the same tool.
		if kind == "item.updated" || len(item.Status) != 0 ||
			json.Unmarshal(item.Tool, &tool) != nil || tool == "" || !validOpaque(tool, 128) {
			return false
		}
	case "web_search", "todo_list":
		// Provider-specific item payloads stay in the raw artifact.
	default:
		return false
	}

	previous, seen := d.items[item.ID]
	if seen && (previous.finished || previous.kind != item.Type || previous.tool != tool) {
		return false
	}
	switch kind {
	case "item.started":
		if seen {
			return false
		}
		d.items[item.ID] = codexItemState{kind: item.Type, tool: tool}
		d.pending++
	case "item.updated":
		return seen
	default: // item.completed
		if tool != "" && !seen {
			return false
		}
		if seen {
			d.pending--
		}
		d.items[item.ID] = codexItemState{kind: item.Type, finished: true}
	}
	return true
}

func validCodexItemStatus(eventKind, itemType string, raw jsontext.Value) bool {
	var status string
	if json.Unmarshal(raw, &status) != nil {
		return false
	}
	if eventKind != "item.completed" {
		return status == "in_progress"
	}
	// Codex exec's command status enum alone includes declined.
	return status == "completed" || status == "failed" ||
		(status == "declined" && itemType == "command_execution")
}

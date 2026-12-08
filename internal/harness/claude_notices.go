package harness

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"slices"
	"strings"
)

// Validate the parts of the notification envelope that distinguish lifecycle
// evidence from ordinary progress. Other provider metadata stays in stdout.
type claudeNotice struct {
	Level      string           `json:"level"`
	Content    *string          `json:"content"`
	Tag        string           `json:"tag"`
	Prevent    bool             `json:"prevent_continuation"`
	Permission ClaudePermission `json:"permissionMode"`
	Status     jsontext.Value   `json:"status"`
	Outcome    string           `json:"outcome"`
	State      string           `json:"state"`
	Reason     string           `json:"reason"`
	Task       string           `json:"task_id"`
	Tool       string           `json:"tool_name"`
	ToolID     string           `json:"tool_use_id"`
	Hook       string           `json:"hook_id"`
	Summary    *string          `json:"summary"`
	Original   string           `json:"original_model"`
	Fallback   string           `json:"fallback_model"`
	Tokens     *int             `json:"estimated_tokens"`
	Attempt    *int             `json:"attempt"`
	Lost       []string         `json:"lost"`
	Files      jsontext.Value   `json:"files"`
	FileErrors []jsontext.Value `json:"failed"`
	Tasks      jsontext.Value   `json:"tasks"`
	Patch      jsontext.Value   `json:"patch"`
	Commands   jsontext.Value   `json:"commands"`
	Compaction jsontext.Value   `json:"compact_metadata"`
}

func (d *claudeDecoder) notice(line []byte, subtype string) bool {
	var n claudeNotice
	if json.Unmarshal(line, &n) != nil {
		return false
	}
	switch subtype {
	case "informational":
		d.failed = d.failed || n.Prevent || n.Tag == "settings_not_in_effect"
		return n.Content != nil && oneOf(n.Level, "info", "notice", "suggestion", "warning")
	case "permission_denied":
		d.failed = d.failed || !d.partialToolDenials
		return validClaudeID(n.Tool) && validClaudeID(n.ToolID)
	case "model_refusal_fallback":
		d.failed = d.failed || d.requested != ""
		return validClaudeID(n.Original) && validClaudeID(n.Fallback) && n.Original != n.Fallback
	case "model_refusal_no_fallback":
		d.failed = true
		return validClaudeID(n.Original)
	case "session_writes_lost":
		d.failed = true
		return len(n.Lost) != 0
	case "status":
		return (n.Permission == "" || n.Permission == d.permission) &&
			(string(n.Status) == `"compacting"` || n.Status.Kind() == 'n')
	case "hook_started", "hook_progress":
		return validClaudeID(n.Hook)
	case "hook_response":
		d.failed = d.failed || n.Outcome == "error" || n.Outcome == "cancelled"
		return validClaudeID(n.Hook) && oneOf(n.Outcome, "success", "error", "cancelled")
	case "plugin_install":
		d.failed = d.failed || string(n.Status) == `"failed"`
		return oneOf(string(n.Status), `"started"`, `"installed"`, `"failed"`, `"completed"`)
	case "api_retry":
		d.turnOpen = d.turnOpen || d.initialized
		return n.Attempt != nil && *n.Attempt > 0
	case "worker_shutting_down":
		return validClaudeID(n.Reason)
	}
	if !d.initialized {
		return false
	}
	switch subtype {
	case "task_notification":
		return validClaudeID(n.Task) && n.Summary != nil &&
			oneOf(string(n.Status), `"completed"`, `"failed"`, `"stopped"`)
	case "task_started", "task_progress":
		return validClaudeID(n.Task)
	case "task_updated":
		return validClaudeID(n.Task) && n.Patch.Kind() == '{'
	case "background_tasks_changed":
		return n.Tasks.Kind() == '['
	case "files_persisted":
		d.failed = d.failed || len(n.FileErrors) != 0
		return n.Files.Kind() == '[' && n.FileErrors != nil
	case "session_state_changed":
		return oneOf(n.State, "idle", "running", "requires_action")
	case "thinking_tokens":
		d.turnOpen = true
		return n.Tokens != nil && *n.Tokens >= 0
	case "commands_changed":
		return n.Commands.Kind() == '['
	case "compact_boundary":
		return n.Compaction.Kind() == '{'
	default:
		return false
	}
}

func (d *claudeDecoder) progress(line []byte, kind string) bool {
	var n struct {
		Suggestion *string        `json:"suggestion"`
		Summary    *string        `json:"summary"`
		Tool       string         `json:"tool_name"`
		ToolID     string         `json:"tool_use_id"`
		Elapsed    *float64       `json:"elapsed_time_seconds"`
		Heartbeat  bool           `json:"heartbeat"`
		Parent     jsontext.Value `json:"parent_tool_use_id"`
		Output     []string       `json:"output"`
		Error      string         `json:"error"`
		Rate       struct {
			Status string `json:"status"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(line, &n) != nil {
		return false
	}
	switch kind {
	case "auth_status":
		d.failed = d.failed || n.Error != ""
		return n.Output != nil
	case "rate_limit_event":
		d.failed = d.failed || n.Rate.Status == "rejected"
		return oneOf(n.Rate.Status, "allowed", "allowed_warning", "rejected")
	case "prompt_suggestion":
		return d.results > 0 && n.Suggestion != nil
	case "tool_progress":
		if !d.initialized || !validClaudeID(n.Tool) || !validClaudeID(n.ToolID) || n.Elapsed == nil || *n.Elapsed < 0 {
			return false
		}
		// The SDK reserves hook- heartbeat IDs for hooks, including SessionEnd.
		d.turnOpen = d.turnOpen || n.Heartbeat && n.Parent.Kind() == 'n' && !strings.HasPrefix(n.ToolID, "hook-")
		return true
	case "tool_use_summary":
		return d.initialized && n.Summary != nil
	default:
		return false
	}
}

func oneOf(value string, choices ...string) bool {
	return slices.Contains(choices, value)
}

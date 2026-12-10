package harness

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"path/filepath"
	"strings"
)

// One print process accepts one stdin prompt and may run later turns prompted
// by background-task notifications. Provider result frames remain progress
// observations until stdout is complete and the aggregate can be finalized.
type claudeDecoder struct {
	requested string
	// version is the release discovery detected for this CLI.
	version            string
	partialToolDenials bool
	permission         ClaudePermission
	session            string
	model              string
	records            map[string]bool
	results            int
	initialized        bool
	turnOpen           bool
	failed             bool
	invalid            bool
}

type claudeFrame struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Session string `json:"session_id"`
	UUID    string `json:"uuid"`
}

func (d *claudeDecoder) decode(line []byte) Event {
	var frame claudeFrame
	if !d.invalid && json.Unmarshal(line, &frame) == nil && d.record(frame) && d.observe(line, frame) {
		return Event{Kind: EventProgress}
	}
	// A later record cannot repair unknown, malformed or conflicting output.
	d.invalid = true
	return Event{Kind: EventMalformed}
}

func (d *claudeDecoder) record(frame claudeFrame) bool {
	id := strings.ToLower(frame.UUID)
	if !cliUUID.MatchString(id) || !cliUUID.MatchString(frame.Session) || d.records[id] {
		return false
	}
	if d.session == "" {
		d.session = frame.Session
	}
	d.records[id] = true
	return frame.Session == d.session
}

func (d *claudeDecoder) observe(line []byte, frame claudeFrame) bool {
	switch frame.Type {
	case "system":
		switch frame.Subtype {
		case "init":
			return d.initialize(line)
		default:
			return d.notice(line, frame.Subtype)
		}
	case "assistant", "user":
		return d.message(line, frame.Type)
	case "result":
		return d.result(line, frame.Subtype)
	default:
		return d.progress(line, frame.Type)
	}
}

func (d *claudeDecoder) initialize(line []byte) bool {
	var init struct {
		Version    string           `json:"claude_code_version"`
		Directory  string           `json:"cwd"`
		Model      string           `json:"model"`
		Permission ClaudePermission `json:"permissionMode"`
	}
	if d.initialized || d.results != 0 || json.Unmarshal(line, &init) != nil {
		return false
	}
	// The process must report the compatible release discovery detected.
	if release, err := compatibleClaudeRelease(init.Version); err != nil || release != d.version ||
		!filepath.IsAbs(init.Directory) ||
		strings.ContainsRune(init.Directory, 0) || !validClaudeID(init.Model) || init.Permission != d.permission {
		return false
	}
	d.initialized, d.turnOpen = true, true
	d.observeModel(init.Model)
	return true
}

func (d *claudeDecoder) observeModel(model string) {
	if d.requested == "" {
		return // Native model selection is used without an explicit override.
	}
	requested, model := claudeBaseModel(d.requested), claudeBaseModel(model)
	switch requested {
	case "default", "best", "fable", "sonnet", "opus", "haiku":
		// An alias may be echoed before the first concrete provider ID arrives.
		if model == requested && d.model == "" {
			return
		}
		if d.model == "" {
			d.model = model
		}
		d.failed = d.failed || model != d.model
	default:
		d.failed = d.failed || requested != model
	}
}

type claudeMessage struct {
	Parent      jsontext.Value `json:"parent_tool_use_id"`
	Agent       string         `json:"agent_id"`
	Error       string         `json:"error"`
	Aborted     bool           `json:"aborted"`
	ShouldQuery *bool          `json:"shouldQuery"`
	Message     struct {
		ID      string         `json:"id"`
		Type    string         `json:"type"`
		Role    string         `json:"role"`
		Model   string         `json:"model"`
		Content jsontext.Value `json:"content"`
	} `json:"message"`
}

func (d *claudeDecoder) message(line []byte, kind string) bool {
	var body claudeMessage
	if !d.initialized || json.Unmarshal(line, &body) != nil || body.Message.Role != kind {
		return false
	}
	main := body.Parent.Kind() == 'n'
	if main {
		if body.Agent != "" {
			return false
		}
	} else {
		var parent string
		if body.Parent.Kind() != '"' || json.Unmarshal(body.Parent, &parent) != nil || !validClaudeID(parent) ||
			body.Agent != "" && !validClaudeID(body.Agent) {
			return false
		}
	}

	if kind == "user" {
		if body.Message.Content.Kind() != '"' && body.Message.Content.Kind() != '[' {
			return false
		}
		d.turnOpen = d.turnOpen || main && (body.ShouldQuery == nil || *body.ShouldQuery)
		return true
	}
	if body.Message.Type != "message" || !validClaudeID(body.Message.ID) || !validClaudeID(body.Message.Model) ||
		body.Message.Content.Kind() != '[' {
		return false
	}
	d.failed = d.failed || body.Error != "" || body.Aborted
	if main {
		d.turnOpen = true
		// Local commands and diagnostics can emit a client-generated message.
		if body.Message.Model != "<synthetic>" {
			d.observeModel(body.Message.Model)
		}
	}
	return true
}

type claudeResultFrame struct {
	APIError      *int           `json:"api_error_status"`
	IsError       *bool          `json:"is_error"`
	Index         *int           `json:"result_index"`
	Turns         *int           `json:"num_turns"`
	Stop          jsontext.Value `json:"stop_reason"`
	Terminal      string         `json:"terminal_reason"`
	LocalCommand  string         `json:"local_command"`
	Text          *string        `json:"result"`
	Errors        []string       `json:"errors"`
	StartupReason string         `json:"startup_failure_reason"`
	Denials       []struct {
		ToolName string         `json:"tool_name"`
		ToolID   string         `json:"tool_use_id"`
		Input    jsontext.Value `json:"tool_input"`
	} `json:"permission_denials"`
	Origin *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Parent jsontext.Value `json:"parent_tool_use_id"`
	Agent  string         `json:"agent_id"`
}

func (d *claudeDecoder) result(line []byte, subtype string) bool {
	var body claudeResultFrame
	var stop *string
	// The result must carry stop_reason, including when its value is null.
	if json.Unmarshal(line, &body) != nil || body.IsError == nil ||
		body.Index == nil || *body.Index != d.results || body.Turns == nil || *body.Turns < 0 ||
		len(body.Stop) == 0 || json.Unmarshal(body.Stop, &stop) != nil ||
		body.Denials == nil || body.Agent != "" || len(body.Parent) != 0 && body.Parent.Kind() != 'n' {
		return false
	}
	for _, denial := range body.Denials {
		if !validClaudeID(denial.ToolName) || !validClaudeID(denial.ToolID) || denial.Input.Kind() != '{' {
			return false
		}
	}
	origin := ""
	if body.Origin != nil {
		origin = body.Origin.Kind
		if origin == "" {
			return false
		}
	}
	if d.results == 0 {
		if origin != "" && origin != "human" || !d.initialized && subtype != "error_during_execution" {
			return false
		}
	} else if !d.initialized || origin != "task-notification" {
		return false
	}

	failed := *body.IsError || body.APIError != nil || len(body.Denials) != 0 && !d.partialToolDenials
	switch subtype {
	case "success":
		// Native API errors can use the success-shaped arm with is_error=true.
		if body.Text == nil || len(body.Errors) != 0 || body.StartupReason != "" {
			return false
		}
		// A UserPromptSubmit hook can skip the primary prompt and still emit
		// this arm. A local command provides evidence of zero-turn completion.
		failed = failed || body.Terminal != "" && body.Terminal != "completed" ||
			stop != nil && !oneOf(*stop, "end_turn", "stop_sequence", "") ||
			d.results == 0 && *body.Turns == 0 && !validClaudeID(body.LocalCommand)
	case "error_during_execution", "error_max_turns", "error_max_budget_usd", "error_max_structured_output_retries":
		if !*body.IsError || body.Text != nil || len(body.Errors) == 0 ||
			body.StartupReason != "" && (d.initialized || origin != "") {
			return false
		}
		failed = true
	default:
		return false
	}

	d.results++
	d.failed = d.failed || failed
	// An empty coalesced notification result precedes the result that
	// actually completes the shared turn.
	d.turnOpen = origin == "task-notification" && *body.Turns == 0 && !*body.IsError
	return true
}

func (d *claudeDecoder) finalize() (*Result, bool) {
	if d.invalid || d.turnOpen {
		return nil, false
	}
	if d.results == 0 {
		return nil, true
	}
	result := &Result{Status: ResultSuccess}
	if d.failed {
		result.Status = ResultFailure
	}
	if d.initialized {
		result.Continuation.SessionID = d.session
	}
	return result, true
}

func validClaudeID(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && validOpaque(value, 512)
}

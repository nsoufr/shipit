package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	ErrClaudeUnavailable  = errors.New("Claude Code executable unavailable")
	ErrClaudeIncompatible = errors.New("Claude Code CLI capability unavailable")
	ErrClaudeInvocation   = errors.New("invalid Claude Code invocation")
)

// This is the locally inspected CLI reference, not a minimum CLI version
// inferred from the separately versioned Agent SDK.
const claudeReferenceVersion = "2.1.337"

var (
	claudeHelpOption  = regexp.MustCompile(`(?m)^  (?:-[a-zA-Z], )?(--[a-z][a-z0-9-]*)(?:[ \t]|\r?$)`)
	claudeHelpChoices = regexp.MustCompile(`\(choices:\s*([^)]*)\)`)
)

// Claude describes a local executable advertising the supported print
// interface. Discovery does not verify native login or model access.
type Claude struct {
	path     string
	env      []string
	readOnly bool
	Version  string
}

// DiscoverClaude checks only the version and top-level help. Only a trusted
// absolute path may override PATH discovery.
func DiscoverClaude(ctx context.Context, absoluteOverride string) (Claude, error) {
	executable := absoluteOverride
	if executable == "" {
		executable = "claude"
	} else if !filepath.IsAbs(executable) {
		return Claude{}, ErrClaudeUnavailable
	}
	path, err := exec.LookPath(executable)
	if err != nil || !filepath.IsAbs(path) {
		return Claude{}, ErrClaudeUnavailable
	}

	env := nativeCLIEnvironment(os.Environ(), "CLAUDE_CONFIG_DIR")
	version, err := probeCLI(ctx, path, env, ErrClaudeUnavailable, ErrClaudeIncompatible, "--version")
	if err != nil {
		return Claude{}, err
	}
	if strings.TrimSpace(version) != claudeReferenceVersion+" (Claude Code)" {
		return Claude{}, fmt.Errorf("%w: expected Claude Code %s", ErrClaudeIncompatible, claudeReferenceVersion)
	}
	help, err := probeCLI(ctx, path, env, ErrClaudeUnavailable, ErrClaudeIncompatible, "--help")
	if err != nil {
		return Claude{}, err
	}
	if !supportsClaudePrint(help) {
		return Claude{}, fmt.Errorf("%w: help lacks the required print, stream, permission or model settings options", ErrClaudeIncompatible)
	}
	options := cliHelpOptions(claudeHelpOption, help)
	readOnly := options["--restricted"] != "" && options["--strict-mcp-config"] != "" && options["--tools"] != ""
	return Claude{path: path, env: env, readOnly: readOnly, Version: claudeReferenceVersion}, nil
}

func supportsClaudePrint(help string) bool {
	if !strings.Contains(help, "Usage: claude [options] [command] [prompt]") {
		return false
	}
	options := cliHelpOptions(claudeHelpOption, help)
	for _, option := range []string{"--print", "--verbose", "--model", "--settings"} {
		if _, present := options[option]; !present {
			return false
		}
	}
	return claudeHelpHasChoices(options["--input-format"], "text") &&
		claudeHelpHasChoices(options["--output-format"], "stream-json") &&
		claudeHelpHasChoices(options["--permission-mode"], string(ClaudeDontAsk), string(ClaudeAcceptEdits)) &&
		claudeHelpHasChoices(options["--permission-prompts"], "none")
}

func claudeHelpHasChoices(option string, required ...string) bool {
	match := claudeHelpChoices.FindStringSubmatch(option)
	if match == nil {
		return false
	}
	choices := strings.Split(match[1], ",")
	for i := range choices {
		choices[i] = strings.TrimSpace(choices[i])
	}
	for _, choice := range required {
		if !slices.Contains(choices, `"`+choice+`"`) {
			return false
		}
	}
	return true
}

// ClaudePermission selects a supported native permission mode.
type ClaudePermission string

const (
	ClaudeDontAsk     ClaudePermission = "dontAsk"
	ClaudeAcceptEdits ClaudePermission = "acceptEdits"
)

// ClaudeRequest contains trusted runtime choices for one local attempt.
type ClaudeRequest struct {
	Model           string
	Permission      ClaudePermission
	Prompt          string
	Timeout         time.Duration
	SensitiveValues []string
	ReadOnly        bool
	// PartialToolDenials leaves corroborated tool denials to a caller that
	// verifies each tool result independently. Process and model gates still apply.
	PartialToolDenials bool
}

// Invocation supplies a fresh print-stream decoder and passes the prompt on
// stdin. The runner assigns the owned worktree.
func (c Claude) Invocation(req ClaudeRequest) (Invocation, error) {
	if c.path == "" {
		return Invocation{}, ErrClaudeUnavailable
	}
	permission := req.Permission
	if permission == "" {
		permission = ClaudeDontAsk
	}
	if permission != ClaudeDontAsk && permission != ClaudeAcceptEdits {
		return Invocation{}, fmt.Errorf("%w: unsupported permission mode", ErrClaudeInvocation)
	}
	if !validPrompt(req.Prompt) {
		return Invocation{}, fmt.Errorf("%w: prompt must be nonempty UTF-8 text within the stdin limit", ErrClaudeInvocation)
	}
	if strings.EqualFold(claudeBaseModel(strings.TrimSpace(req.Model)), "opusplan") {
		return Invocation{}, fmt.Errorf("%w: composite model alias is unsupported", ErrClaudeInvocation)
	}
	args := []string{"--print", "--verbose", "--input-format=text", "--output-format=stream-json",
		"--permission-mode=" + string(permission), "--permission-prompts=none"}
	if req.ReadOnly {
		if !c.readOnly || permission != ClaudeDontAsk {
			return Invocation{}, fmt.Errorf("%w: restricted read-only tools are unavailable", ErrClaudeInvocation)
		}
		args = append(args, "--restricted", "--strict-mcp-config", "--tools=Read,Glob,Grep")
	}
	if req.Model != "" {
		args = append(args, "--model="+req.Model, `--settings={"fallbackModel":[],"switchModelsOnFlag":false}`)
	}
	decoder := claudeDecoder{requested: req.Model, permission: permission, partialToolDenials: req.PartialToolDenials,
		records: make(map[string]bool)}
	invocation := Invocation{
		Adapter: "claude", Executable: c.path, Args: args, Env: slices.Clone(c.env),
		Stdin: req.Prompt, Timeout: req.Timeout, Decode: decoder.decode, Finalize: decoder.finalize,
		SensitiveValues: slices.Clone(req.SensitiveValues),
	}
	if !invocation.Valid() {
		return Invocation{}, ErrClaudeInvocation
	}
	return invocation, nil
}

func claudeBaseModel(model string) string {
	return strings.TrimSuffix(model, "[1m]")
}

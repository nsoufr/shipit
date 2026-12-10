package harness

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var (
	ErrNativeUnavailable  = errors.New("native harness executable unavailable")
	ErrNativeIncompatible = errors.New("installed harness does not advertise the supported native resume interface")
)

func IsNativeAdapter(adapter string) bool { return adapter == "codex" || adapter == "claude" }

// NativeSessionID accepts only a complete UUID, never a name, prefix or path.
func NativeSessionID(input string) string {
	if cliUUID.MatchString(input) {
		return strings.ToLower(input)
	}
	return ""
}

// NativeCommand selects one exact conversation. The override is available to
// trusted daemon test setup independently of the session socket protocol.
func NativeCommand(ctx context.Context, adapter, override, session, dir, terminal string) (*exec.Cmd, error) {
	if !IsNativeAdapter(adapter) || NativeSessionID(session) != session || session == "" ||
		!filepath.IsAbs(dir) || !ValidTerminal(terminal) {
		return nil, ErrNativeIncompatible
	}
	name := adapter
	if override != "" {
		if !filepath.IsAbs(override) {
			return nil, ErrNativeUnavailable
		}
		name = override
	}
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return nil, ErrNativeUnavailable
	}
	configKey, helpArgs := "CODEX_HOME", []string{"resume", "--help"}
	if adapter == "claude" {
		configKey, helpArgs = "CLAUDE_CONFIG_DIR", []string{"--help"}
	}
	env := nativeCLIEnvironment(os.Environ(), configKey)
	version, err := probeCLI(ctx, path, env, ErrNativeUnavailable, ErrNativeIncompatible, "--version")
	if err != nil {
		return nil, err
	}
	help, err := probeCLI(ctx, path, env, ErrNativeUnavailable, ErrNativeIncompatible, helpArgs...)
	if err != nil {
		return nil, err
	}
	args, env, err := nativeResumeArgs(adapter, session, dir, strings.TrimSpace(version), help, env)
	if err != nil {
		return nil, err
	}
	cmd := localCommand(ctx, path, args, append(env, "TERM="+terminal))
	cmd.Dir = dir
	return cmd, nil
}

func nativeResumeArgs(adapter, session, dir, version, help string, env []string) ([]string, []string, error) {
	if adapter == "codex" {
		options := cliHelpOptions(codexHelpOption, help)
		if version != "codex-cli 0.174.0" || !strings.Contains(help, "Usage: codex resume [OPTIONS] [SESSION_ID]") ||
			options["--no-daemon"] == "" || options["--cd"] == "" {
			return nil, nil, ErrNativeIncompatible
		}
		return []string{"resume", "--no-daemon", "--cd", dir, session}, env, nil
	}
	options := cliHelpOptions(claudeHelpOption, help)
	if _, err := claudeBannerRelease(version); err != nil || !strings.Contains(options["--resume"], "session ID") ||
		!claudeHelpHasChoices(options["--permission-mode"], "manual") {
		return nil, nil, ErrNativeIncompatible
	}
	return []string{"--resume", session, "--permission-mode", "manual"},
		append(env, "CLAUDE_CODE_DISABLE_AGENT_VIEW=1", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1"), nil
}

// DispatchCommand opens an interactive harness in dir with one initial
// prompt operand, exactly as a person would start it. The prompt is a
// single argument, never shell text, and cannot be read as an option.
// A Claude session can be given its conversation's UUID up front with
// --session-id, when ClaudeSessionIDSupported says Claude takes one.
// The session is not bound to a context: the person ends it.
func DispatchCommand(adapter, dir, prompt, sessionID string) (*exec.Cmd, error) {
	if !IsNativeAdapter(adapter) || !filepath.IsAbs(dir) || prompt == "" || strings.HasPrefix(prompt, "-") ||
		sessionID != "" && (adapter != "claude" || NativeSessionID(sessionID) != sessionID) {
		return nil, ErrNativeIncompatible
	}
	args := []string{prompt}
	if sessionID != "" {
		args = []string{"--session-id", sessionID, prompt}
	}
	return personCommand(adapter, dir, args)
}

// ResumeCommand reopens one of the person's own harness conversations, by
// its exact UUID, interactively in dir: claude --resume <id> or codex
// resume <id>.
func ResumeCommand(adapter, dir, sessionID string) (*exec.Cmd, error) {
	if !IsNativeAdapter(adapter) || !filepath.IsAbs(dir) || sessionID == "" || NativeSessionID(sessionID) != sessionID {
		return nil, ErrNativeIncompatible
	}
	args := []string{"--resume", sessionID}
	if adapter == "codex" {
		args = []string{"resume", sessionID}
	}
	return personCommand(adapter, dir, args)
}

// personCommand runs the harness on PATH in dir with the person's
// environment.
func personCommand(adapter, dir string, args []string) (*exec.Cmd, error) {
	path, err := exec.LookPath(adapter)
	if err != nil || !filepath.IsAbs(path) {
		return nil, ErrNativeUnavailable
	}
	cmd := localCommand(context.Background(), path, args, os.Environ())
	cmd.Dir = dir
	return cmd, nil
}

// ClaudeSessionIDSupported reports whether the claude on PATH is a
// compatible Claude Code release whose help offers --session-id.
func ClaudeSessionIDSupported(ctx context.Context) bool {
	path, err := exec.LookPath("claude")
	if err != nil || !filepath.IsAbs(path) {
		return false
	}
	env := nativeCLIEnvironment(os.Environ(), "CLAUDE_CONFIG_DIR")
	version, err := probeCLI(ctx, path, env, ErrNativeUnavailable, ErrNativeIncompatible, "--version")
	if _, incompatible := claudeBannerRelease(version); err != nil || incompatible != nil {
		return false
	}
	help, err := probeCLI(ctx, path, env, ErrNativeUnavailable, ErrNativeIncompatible, "--help")
	_, offered := cliHelpOptions(claudeHelpOption, help)["--session-id"]
	return err == nil && offered
}

// NewSessionID is a random version 4 UUID for a new conversation.
func NewSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func ValidTerminal(term string) bool {
	return len(term) > 0 && len(term) <= 64 && !strings.ContainsFunc(term, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '+' || r == '.')
	})
}

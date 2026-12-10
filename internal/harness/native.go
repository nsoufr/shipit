package harness

import (
	"context"
	"errors"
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
	if version != claudeReferenceVersion+" (Claude Code)" || !strings.Contains(options["--resume"], "session ID") ||
		!claudeHelpHasChoices(options["--permission-mode"], "manual") {
		return nil, nil, ErrNativeIncompatible
	}
	return []string{"--resume", session, "--permission-mode", "manual"},
		append(env, "CLAUDE_CODE_DISABLE_AGENT_VIEW=1", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1"), nil
}

// DispatchCommand opens an interactive harness in dir with one initial
// prompt operand, exactly as a person would start it. The prompt is a
// single argument, never shell text, and cannot be read as an option.
// The session is not bound to a context: the person ends it.
func DispatchCommand(adapter, dir, prompt string) (*exec.Cmd, error) {
	if !IsNativeAdapter(adapter) || !filepath.IsAbs(dir) || prompt == "" || strings.HasPrefix(prompt, "-") {
		return nil, ErrNativeIncompatible
	}
	path, err := exec.LookPath(adapter)
	if err != nil || !filepath.IsAbs(path) {
		return nil, ErrNativeUnavailable
	}
	cmd := localCommand(context.Background(), path, []string{prompt}, os.Environ())
	cmd.Dir = dir
	return cmd, nil
}

func ValidTerminal(term string) bool {
	return len(term) > 0 && len(term) <= 64 && !strings.ContainsFunc(term, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '+' || r == '.')
	})
}

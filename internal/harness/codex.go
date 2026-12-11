package harness

import (
	"bytes"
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
	"unicode/utf8"
)

var (
	ErrCodexUnavailable  = errors.New("Codex executable unavailable")
	ErrCodexIncompatible = errors.New("Codex CLI capability unavailable")
	ErrCodexInvocation   = errors.New("invalid Codex invocation")
)

const (
	cliProbeTimeout = 3 * time.Second
	cliProbeLimit   = 32 << 10
)

var (
	codexVersionLine = regexp.MustCompile(`^codex-cli ([0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)*)$`)
	codexHelpOption  = regexp.MustCompile(`(?m)^[ \t]+(?:-[a-zA-Z], )?(--[a-z][a-z0-9-]*)(?:[ \t]|\r?$)`)
	codexHelpChoices = regexp.MustCompile(`(?m)^[ \t]+\[possible values:[ \t]*([^]]+)\][ \t]*\r?$`)
)

// Codex describes a local executable that advertises the supported exec
// interface. Discovery does not verify native login or model access.
type Codex struct {
	path    string
	env     []string
	Version string
}

// DiscoverCodex checks the installed CLI interface without starting a session.
// Only a trusted absolute path may override PATH discovery.
func DiscoverCodex(ctx context.Context, absoluteOverride string) (Codex, error) {
	executable := absoluteOverride
	if executable == "" {
		executable = "codex"
	} else if !filepath.IsAbs(executable) {
		return Codex{}, ErrCodexUnavailable
	}
	path, err := exec.LookPath(executable)
	if err != nil || !filepath.IsAbs(path) {
		return Codex{}, ErrCodexUnavailable
	}

	env := nativeCLIEnvironment(os.Environ(), "CODEX_HOME")
	versionOutput, err := probeCLI(ctx, path, env, ErrCodexUnavailable, ErrCodexIncompatible, "--version")
	if err != nil {
		return Codex{}, err
	}
	version := codexVersionLine.FindStringSubmatch(strings.TrimSpace(versionOutput))
	if version == nil {
		return Codex{}, fmt.Errorf("%w: unrecognized codex --version", ErrCodexIncompatible)
	}
	help, err := probeCLI(ctx, path, env, ErrCodexUnavailable, ErrCodexIncompatible, "exec", "--help")
	if err != nil {
		return Codex{}, err
	}
	if !supportsCodexExec(help) {
		return Codex{}, fmt.Errorf("%w: codex exec help does not advertise JSONL, stdin, model, color and sandbox options", ErrCodexIncompatible)
	}
	return Codex{path: path, env: env, Version: version[1]}, nil
}

func cliHelpOptions(pattern *regexp.Regexp, help string) map[string]string {
	matches := pattern.FindAllStringSubmatchIndex(help, -1)
	options := make(map[string]string, len(matches))
	for i, match := range matches {
		end := len(help)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		options[help[match[2]:match[3]]] = help[match[1]:end]
	}
	return options
}

func supportsCodexExec(help string) bool {
	options := cliHelpOptions(codexHelpOption, help)
	for _, option := range []string{"--json", "--model", "--color", "--sandbox"} {
		if _, ok := options[option]; !ok {
			return false
		}
	}
	for _, text := range []string{"Usage: codex exec", "[PROMPT]", "read from stdin"} {
		if !strings.Contains(help, text) {
			return false
		}
	}
	return codexHelpHasChoices(options["--color"], "never") &&
		codexHelpHasChoices(options["--sandbox"], string(CodexReadOnly), string(CodexWorkspaceWrite))
}

func codexHelpHasChoices(option string, required ...string) bool {
	match := codexHelpChoices.FindStringSubmatch(option)
	if match == nil {
		return false
	}
	choices := strings.Split(match[1], ",")
	for i := range choices {
		choices[i] = strings.TrimSpace(choices[i])
	}
	for _, choice := range required {
		if !slices.Contains(choices, choice) {
			return false
		}
	}
	return true
}

func probeCLI(ctx context.Context, path string, env []string, unavailable, incompatible error, args ...string) (string, error) {
	bounded, cancel := context.WithTimeout(ctx, cliProbeTimeout)
	defer cancel()
	cmd := localCommand(bounded, path, args, env)
	cmd.WaitDelay = 250 * time.Millisecond
	var output cliProbeOutput
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if cmd.Process == nil {
			return "", unavailable
		}
		// Do not expose subprocess diagnostics, which can contain native data.
		return "", fmt.Errorf("%w: %s did not return bounded output", incompatible, strings.Join(args, " "))
	}
	return output.data.String(), nil
}

type cliProbeOutput struct{ data bytes.Buffer }

func (o *cliProbeOutput) Write(p []byte) (int, error) {
	if len(p) > cliProbeLimit-o.data.Len() {
		return 0, errors.New("probe output exceeds limit")
	}
	return o.data.Write(p)
}

func nativeCLIEnvironment(environ []string, configKey string) []string {
	var env []string
	for _, variable := range environ {
		key, _, _ := strings.Cut(variable, "=")
		switch key {
		case "HOME", configKey, "PATH", "TMPDIR", "SHELL", "USER", "LOGNAME",
			"LANG", "LC_ALL", "LC_CTYPE", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
			"XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS":
			env = append(env, variable)
		}
	}
	return env
}

// CodexAccess selects one of the supported local sandbox policies.
type CodexAccess string

const (
	CodexReadOnly       CodexAccess = "read-only"
	CodexWorkspaceWrite CodexAccess = "workspace-write"
	CodexFullAccess     CodexAccess = "danger-full-access"
)

func (access CodexAccess) sandboxArg() string {
	return "--sandbox=" + string(access)
}

// CodexRequest contains trusted runtime choices for one local attempt.
// Prompt and sensitive values are private inputs.
type CodexRequest struct {
	Options          LaunchOptions
	SkillPrompt      bool
	UseDefaultAccess bool
	Model            string
	Access           CodexAccess
	Prompt           string
	Timeout          time.Duration
	SensitiveValues  []string
}

// Invocation prepares a fresh, single-use decoder and a prompt on stdin.
// The daemon sets the working directory from the owned run bundle.
func (c Codex) Invocation(req CodexRequest) (Invocation, error) {
	if c.path == "" {
		return Invocation{}, ErrCodexUnavailable
	}
	access := req.Access
	if access == "" && !req.UseDefaultAccess {
		access = CodexReadOnly
	}
	if access != "" && access != CodexReadOnly && access != CodexWorkspaceWrite && access != CodexFullAccess {
		return Invocation{}, fmt.Errorf("%w: unsupported access mode", ErrCodexInvocation)
	}
	if !validPrompt(req.Prompt, req.SkillPrompt) {
		return Invocation{}, fmt.Errorf("%w: prompt must be nonempty UTF-8 text within the stdin limit", ErrCodexInvocation)
	}
	args := []string{"exec", "--json", "--color=never"}
	if access != "" {
		args = append(args, access.sandboxArg())
	}
	if req.Model != "" {
		args = append(args, "--model="+req.Model)
	}
	options, err := req.Options.batchOptions("codex")
	if err != nil {
		return Invocation{}, err
	}
	args = append(args, options...)
	decoder := codexDecoder{items: make(map[string]codexItemState)}
	invocation := Invocation{
		Adapter: "codex", Executable: c.path, Args: append(args, "-"),
		Env: slices.Clone(c.env), Stdin: req.Prompt, skillPrompt: req.SkillPrompt, Timeout: req.Timeout,
		Decode: decoder.decode, OversizedProgress: codexOversizedProgress, SensitiveValues: slices.Clone(req.SensitiveValues),
	}
	if !invocation.Valid() {
		return Invocation{}, ErrCodexInvocation
	}
	return invocation, nil
}

func promptLimit(skill bool) int {
	if skill {
		return 2 * MaxStdinBytes
	}
	return MaxStdinBytes
}

func validPrompt(prompt string, skill bool) bool {
	return len(prompt) <= promptLimit(skill) && strings.TrimSpace(prompt) != "" &&
		utf8.ValidString(prompt) && !strings.ContainsRune(prompt, 0)
}

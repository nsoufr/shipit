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
	codexProbeTimeout = 3 * time.Second
	codexProbeLimit   = 32 << 10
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

	env := codexEnvironment(os.Environ())
	versionOutput, err := probeCodex(ctx, path, env, "--version")
	if err != nil {
		return Codex{}, err
	}
	version := codexVersionLine.FindStringSubmatch(strings.TrimSpace(versionOutput))
	if version == nil {
		return Codex{}, fmt.Errorf("%w: unrecognized codex --version", ErrCodexIncompatible)
	}
	help, err := probeCodex(ctx, path, env, "exec", "--help")
	if err != nil {
		return Codex{}, err
	}
	if !supportsCodexExec(help) {
		return Codex{}, fmt.Errorf("%w: codex exec help does not advertise JSONL, stdin, model, color and sandbox options", ErrCodexIncompatible)
	}
	return Codex{path: path, env: env, Version: version[1]}, nil
}

func supportsCodexExec(help string) bool {
	matches := codexHelpOption.FindAllStringSubmatchIndex(help, -1)
	options := make(map[string]string, len(matches))
	for i, match := range matches {
		end := len(help)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		options[help[match[2]:match[3]]] = help[match[1]:end]
	}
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

func probeCodex(ctx context.Context, path string, env []string, args ...string) (string, error) {
	bounded, cancel := context.WithTimeout(ctx, codexProbeTimeout)
	defer cancel()
	cmd := localCommand(bounded, path, args, env)
	cmd.WaitDelay = 250 * time.Millisecond
	var output codexProbeOutput
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if cmd.Process == nil {
			return "", ErrCodexUnavailable
		}
		// Do not expose subprocess diagnostics, which can contain native data.
		return "", fmt.Errorf("%w: codex %s did not return bounded output", ErrCodexIncompatible, strings.Join(args, " "))
	}
	return output.data.String(), nil
}

type codexProbeOutput struct{ data bytes.Buffer }

func (o *codexProbeOutput) Write(p []byte) (int, error) {
	if len(p) > codexProbeLimit-o.data.Len() {
		return 0, ErrCodexIncompatible
	}
	return o.data.Write(p)
}

func codexEnvironment(environ []string) []string {
	var env []string
	for _, variable := range environ {
		key, _, _ := strings.Cut(variable, "=")
		switch key {
		case "HOME", "CODEX_HOME", "PATH", "TMPDIR", "SHELL", "USER", "LOGNAME",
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
)

// CodexRequest contains trusted runtime choices for one local attempt.
// Prompt and sensitive values are private inputs.
type CodexRequest struct {
	Model           string
	Access          CodexAccess
	Prompt          string
	Timeout         time.Duration
	SensitiveValues []string
}

// Invocation prepares a fresh, single-use decoder and a prompt on stdin.
// The daemon sets the working directory from the owned run bundle.
func (c Codex) Invocation(req CodexRequest) (Invocation, error) {
	if c.path == "" {
		return Invocation{}, ErrCodexUnavailable
	}
	access := req.Access
	if access == "" {
		access = CodexReadOnly
	}
	if access != CodexReadOnly && access != CodexWorkspaceWrite {
		return Invocation{}, fmt.Errorf("%w: unsupported access mode", ErrCodexInvocation)
	}
	if len(req.Prompt) > MaxStdinBytes || strings.TrimSpace(req.Prompt) == "" ||
		!utf8.ValidString(req.Prompt) || strings.ContainsRune(req.Prompt, 0) {
		return Invocation{}, fmt.Errorf("%w: prompt must be nonempty UTF-8 text within the stdin limit", ErrCodexInvocation)
	}
	args := []string{"exec", "--json", "--color=never", "--sandbox=" + string(access)}
	if req.Model != "" {
		args = append(args, "--model="+req.Model)
	}
	decoder := codexDecoder{items: make(map[string]codexItemState)}
	invocation := Invocation{
		Adapter: "codex", Executable: c.path, Args: append(args, "-"),
		Env: slices.Clone(c.env), Stdin: req.Prompt, Timeout: req.Timeout,
		Decode: decoder.decode, SensitiveValues: slices.Clone(req.SensitiveValues),
	}
	if !invocation.Valid() {
		return Invocation{}, ErrCodexInvocation
	}
	return invocation, nil
}

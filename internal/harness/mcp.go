package harness

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/mcp"
)

// runLeaseEnv is the variable that carries a run's credential. Codex
// gives a server only the variables its registration names.
const runLeaseEnv = "SHIPIT_FLOW_CREDENTIAL"

// CardServer registers shipit mcp, Shipit's card tools for one card, on the
// command line of one launch. Nothing is written to a harness's
// configuration. The zero value registers nothing.
type CardServer struct {
	// Executable is the absolute path of the running Shipit executable.
	Executable string
	// ConfigDir is the configuration directory of the session's shipit
	// commands, which the server reads for their backend guard, and
	// RuntimeDir the runtime directory of the daemon it asks. They are
	// arguments because Codex gives a server none of the SHIPIT_
	// variables of its session. An empty one is left to the server's
	// environment.
	ConfigDir, RuntimeDir string
	// Run marks the server of an autopilot run: it sends the run's
	// credential, the run ends when it cannot start, and its tools are
	// approved, because nobody can answer. The server of a session a
	// person started sends no credential and the person's own permission
	// settings decide.
	Run bool
	// ProjectID, TaskID and Actor are fixed for the life of the server.
	ProjectID, TaskID, Actor string
}

// Registered reports whether s registers a server.
func (s CardServer) Registered() bool { return s != (CardServer{}) }

// ErrCardServer is a card server that no harness's command line can
// register: its executable or one of its directories is not an absolute
// path of text, or its project, card or actor is missing, is not text or
// reads as an option. It is an ErrNativeIncompatible.
var ErrCardServer = fmt.Errorf("%w: the card server cannot be registered on a command line", ErrNativeIncompatible)

// Check reports, with ErrCardServer, a server that cannot be registered.
// The zero value registers nothing and passes.
func (s CardServer) Check() error {
	if !s.Registered() {
		return nil
	}
	text := func(value string) bool { return utf8.ValidString(value) && !strings.ContainsRune(value, 0) }
	if !filepath.IsAbs(s.Executable) || !text(s.Executable) {
		return ErrCardServer
	}
	for _, dir := range []string{s.ConfigDir, s.RuntimeDir} {
		if !text(dir) || dir != "" && !filepath.IsAbs(dir) {
			return ErrCardServer
		}
	}
	for _, value := range []string{s.ProjectID, s.TaskID, s.Actor} {
		if value == "" || !text(value) || strings.HasPrefix(value, "-") {
			return ErrCardServer
		}
	}
	return nil
}

// command is the server's arguments after its executable.
func (s CardServer) command() []string {
	var args []string
	if s.ConfigDir != "" {
		args = append(args, "--config-dir", s.ConfigDir)
	}
	if s.RuntimeDir != "" {
		args = append(args, "--runtime-dir", s.RuntimeDir)
	}
	scope := "session"
	if s.Run {
		scope = "run"
	}
	return append(args, "mcp", "--scope", scope, "--project-id", s.ProjectID, "--task-id", s.TaskID, "--actor", s.Actor)
}

// args are the harness options that register the server: one attached
// --mcp-config for Claude Code, whose value is the JSON of a .mcp.json
// file, and -c overrides of mcp_servers.shipit for Codex, each value
// encoded as TOML. The credential is never among them.
func (s CardServer) args(adapter string) ([]string, error) {
	if err := s.Check(); err != nil || !s.Registered() {
		return nil, err
	}
	if adapter == "claude" {
		type server struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		}
		config, _ := json.Marshal(struct {
			Servers map[string]server `json:"mcpServers"`
		}{map[string]server{mcp.ServerName: {s.Executable, s.command()}}})
		args := []string{"--mcp-config=" + string(config)}
		if s.Run {
			for _, tool := range mcp.CardTools() {
				args = append(args, "--allowedTools=mcp__"+mcp.ServerName+"__"+tool)
			}
		}
		return args, nil
	}
	key := "mcp_servers." + mcp.ServerName + "."
	args := []string{"-c", key + "command=" + tomlString(s.Executable), "-c", key + "args=" + tomlStrings(s.command())}
	if s.Run {
		args = append(args, "-c", key+"env_vars="+tomlStrings([]string{runLeaseEnv}),
			"-c", key+"required=true", "-c", key+"default_tools_approval_mode="+tomlString("approve"))
	}
	return args, nil
}

// tomlString encodes valid UTF-8 text as a TOML basic string on one line.
func tomlString(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range text {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlStrings encodes a TOML array of strings.
func tomlStrings(list []string) string {
	encoded := make([]string, len(list))
	for i, text := range list {
		encoded[i] = tomlString(text)
	}
	return "[" + strings.Join(encoded, ",") + "]"
}

// ClaudeMCPConfigSupported reports whether the claude on PATH is a
// compatible Claude Code release whose help offers --mcp-config, the
// option that registers the server.
func ClaudeMCPConfigSupported(ctx context.Context) bool {
	return claudeOffers(ctx, "--mcp-config")
}

// claudeOffers reports whether the claude on PATH is a compatible Claude
// Code release whose help lists option.
func claudeOffers(ctx context.Context, option string) bool {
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
	_, offered := cliHelpOptions(claudeHelpOption, help)[option]
	return err == nil && offered
}

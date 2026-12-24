package harness

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/sessionhost"
)

var (
	ErrNativeUnavailable  = errors.New("harness executable unavailable")
	ErrNativeIncompatible = errors.New("installed harness does not advertise the supported resume interface")
)

// NativeReleases names, for a person, the releases ResumeRunCommand
// reopens a run's conversation with.
const NativeReleases = "Codex " + codexReferenceVersion + " or later, or Claude Code " + claudeReferenceVersion + " or later in 2.x"

func IsNativeAdapter(adapter string) bool { return adapter == "codex" || adapter == "claude" }

// NativeSessionID accepts only a complete UUID, never a name, prefix or path.
func NativeSessionID(input string) string {
	if cliUUID.MatchString(input) {
		return strings.ToLower(input)
	}
	return ""
}

const (
	codexReferenceVersion = "0.174.0"
	// codexRelease is the Codex release whose interfaces Shipit verified.
	codexRelease = "codex-cli " + codexReferenceVersion
)

// codexResumeRelease accepts a codex --version banner of the reference
// release or any later one: the caller checks that the CLI's own help still
// offers the interface. A prerelease precedes its release.
func codexResumeRelease(banner string) bool {
	match := codexVersionLine.FindStringSubmatch(banner)
	if match == nil {
		return false
	}
	release, _, _ := strings.Cut(match[1], "+")
	release, _, prerelease := strings.Cut(release, "-")
	v, ok := parseRelease(release)
	ref, _ := parseRelease(codexReferenceVersion)
	order := slices.Compare(v[:], ref[:])
	return ok && (order > 0 || order == 0 && !prerelease)
}

// Shipit's own sessions keep the person in Shipit's background session
// instead of the harness's own view of its agents, for that process only:
// Shipit never changes the harness's configuration files.
const (
	// claudeAgentViewOff turns off Claude Code's agent view, and with it
	// background agents, --bg and /background, so ← on the prompt does not
	// background the session into Claude's own agent view.
	claudeAgentViewOff = "CLAUDE_CODE_DISABLE_AGENT_VIEW"
	// claudeBackgroundTasksOff keeps Claude Code from leaving a command
	// running after the session of a reopened run ends.
	claudeBackgroundTasksOff = "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS"
	// codexAgentsKeyOff unbinds the key that opens Codex's agent command
	// center. Codex refuses to start on a keymap it cannot read, so Shipit
	// passes it only to a Codex that accepts it (CodexAgentsKeyOffSupported).
	codexAgentsKeyOff = "tui.keymap.global.open_agents=[]"
)

// DispatchCommand opens an interactive harness in dir with one initial
// prompt operand, exactly as a person would start it. The prompt is a
// single argument, never shell text, and cannot be read as an option.
// A Claude session can be given its conversation's UUID up front with
// --session-id, when ClaudeSessionIDSupported says Claude takes one.
// Claude starts without its agent view; Codex starts without its agents
// key when agentsKeyOff says it accepts that.
// The session is not bound to a context: the person ends it.
func DispatchCommand(adapter, dir, prompt, sessionID string, agentsKeyOff bool, launch LaunchOptions) (*exec.Cmd, error) {
	if !IsNativeAdapter(adapter) || !filepath.IsAbs(dir) || prompt == "" || strings.HasPrefix(prompt, "-") ||
		sessionID != "" && (adapter != "claude" || NativeSessionID(sessionID) != sessionID) {
		return nil, ErrNativeIncompatible
	}
	args := []string{prompt}
	if sessionID != "" {
		args = []string{"--session-id", sessionID, prompt}
	}
	return personCommand(adapter, dir, nil, launch, args, agentsKeyOff)
}

// ResumeCommand reopens one of the person's own harness conversations, by
// its exact UUID, interactively in dir: claude --resume <id> or codex
// resume <id>, as DispatchCommand starts them. Both resume forms take every
// launch option.
func ResumeCommand(adapter, dir, sessionID string, agentsKeyOff bool, launch LaunchOptions) (*exec.Cmd, error) {
	if !IsNativeAdapter(adapter) || !filepath.IsAbs(dir) || sessionID == "" || NativeSessionID(sessionID) != sessionID {
		return nil, ErrNativeIncompatible
	}
	if adapter == "codex" {
		return personCommand(adapter, dir, []string{"resume"}, launch, []string{sessionID}, agentsKeyOff)
	}
	return personCommand(adapter, dir, nil, launch, []string{"--resume", sessionID}, agentsKeyOff)
}

// ResumeRunCommand reopens the conversation of an ended autopilot run in
// dir, the run's own checkout. It first asks the harness on PATH for its
// release and its help, because Shipit relies on more than ResumeCommand
// does: the session must continue that exact conversation in that directory,
// and its work must end with it. Codex therefore runs its app server
// embedded, and Claude runs no background tasks.
func ResumeRunCommand(ctx context.Context, adapter, dir, sessionID string, launch LaunchOptions) (*exec.Cmd, error) {
	if !IsNativeAdapter(adapter) || !filepath.IsAbs(dir) || sessionID == "" || NativeSessionID(sessionID) != sessionID {
		return nil, ErrNativeIncompatible
	}
	path, err := exec.LookPath(adapter)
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
	version = strings.TrimSpace(version)
	if adapter == "codex" {
		options := cliHelpOptions(codexHelpOption, help)
		if !codexResumeRelease(version) || !strings.Contains(help, "Usage: codex resume [OPTIONS] [SESSION_ID]") ||
			options["--no-daemon"] == "" || options["--cd"] == "" {
			return nil, ErrNativeIncompatible
		}
		return personCommand(adapter, dir, []string{"resume", "--no-daemon", "--cd", dir}, launch, []string{sessionID}, CodexAgentsKeyOffSupported(ctx))
	}
	if _, err := claudeBannerRelease(version); err != nil || !strings.Contains(cliHelpOptions(claudeHelpOption, help)["--resume"], "session ID") {
		return nil, ErrNativeIncompatible
	}
	cmd, err := personCommand(adapter, dir, nil, launch, []string{"--resume", sessionID}, false)
	if err == nil {
		cmd.Env = switchOn(cmd.Env, claudeBackgroundTasksOff)
	}
	return cmd, err
}

// switchOn sets an environment switch, whatever value env had for it.
func switchOn(env []string, name string) []string {
	return append(slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") }), name+"=1")
}

// LaunchOptions are the person's configured settings for a session. An
// empty field passes nothing, leaving the harness's own default.
// Permission is Claude Code's permission mode; Sandbox and Approval are
// Codex's sandbox and approval policy. Values are validated by the
// configuration; none may start with a dash, and directories are absolute.
type LaunchOptions struct {
	Model, Effort, Permission, Sandbox, Approval string
	AddDirs                                      []string
}

// args are the harness options for the settings. Claude's --add-dir takes
// several values, so each directory is attached with = and cannot absorb
// the operand that follows.
func (o LaunchOptions) args(adapter string) ([]string, error) {
	for _, value := range []string{o.Model, o.Effort, o.Permission, o.Sandbox, o.Approval} {
		if strings.HasPrefix(value, "-") {
			return nil, ErrNativeIncompatible
		}
	}
	for _, dir := range o.AddDirs {
		if !filepath.IsAbs(dir) {
			return nil, ErrNativeIncompatible
		}
	}
	var args []string
	option := func(name, value string) {
		if value != "" {
			args = append(args, name, value)
		}
	}
	if adapter == "claude" {
		for _, dir := range o.AddDirs {
			args = append(args, "--add-dir="+dir)
		}
		option("--model", o.Model)
		option("--effort", o.Effort)
		option("--permission-mode", o.Permission)
		return args, nil
	}
	option("-m", o.Model)
	if o.Effort != "" {
		option("-c", `model_reasoning_effort="`+o.Effort+`"`)
	}
	if o.Sandbox != "" {
		args = append(args, CodexAccess(o.Sandbox).sandboxArg())
	}
	option("-a", o.Approval)
	for _, dir := range o.AddDirs {
		option("--add-dir", dir)
	}
	return args, nil
}

// personCommand runs the harness on PATH in dir with the person's
// environment: claude with its agent view off, and codex, after its
// subcommand, with its agents key unbound when agentsKeyOff. The launch
// options precede the operands.
func personCommand(adapter, dir string, subcommand []string, launch LaunchOptions, args []string, agentsKeyOff bool) (*exec.Cmd, error) {
	return personCommandAt(adapter, adapter, dir, subcommand, launch, args, agentsKeyOff, os.Environ())
}

func ManagedCodexCommand(path, dir, prompt string, launch LaunchOptions) (*exec.Cmd, error) {
	if path == "" {
		path = "codex"
	}
	env := nativeCLIEnvironment(os.Environ(), "CODEX_HOME")
	return personCommandAt("codex", path, dir, []string{"--no-daemon"}, launch, []string{prompt}, false, env)
}

func personCommandAt(adapter, path, dir string, subcommand []string, launch LaunchOptions, args []string, agentsKeyOff bool, env []string) (*exec.Cmd, error) {
	options, err := launch.args(adapter)
	if err != nil {
		return nil, err
	}
	path, err = exec.LookPath(path)
	if err != nil || !filepath.IsAbs(path) {
		return nil, ErrNativeUnavailable
	}
	if adapter == "claude" {
		env = switchOn(env, claudeAgentViewOff)
	} else if agentsKeyOff {
		subcommand = append(subcommand, "-c", codexAgentsKeyOff)
	}
	cmd := localCommand(context.Background(), path, slices.Concat(subcommand, options, args), env)
	cmd.Dir = dir
	return cmd, nil
}

// CodexAgentsKeyOffSupported reports whether the codex on PATH starts with
// its agents key unbound: the verified release does, and any other must
// load its configuration with the override, which codex -c ... features
// list checks without starting a session.
func CodexAgentsKeyOffSupported(ctx context.Context) bool {
	path, err := exec.LookPath("codex")
	if err != nil || !filepath.IsAbs(path) {
		return false
	}
	// The probes read the configuration the session will, so they get the
	// person's environment, without what no session gets: the SHIPIT_
	// variables the process that probes reads for itself.
	env := sessionhost.Environment(os.Environ())
	version, err := probeCLI(ctx, path, env, ErrNativeUnavailable, ErrNativeIncompatible, "--version")
	if err == nil && strings.TrimSpace(version) == codexRelease {
		return true
	}
	_, err = probeCLI(ctx, path, env, ErrNativeUnavailable, ErrNativeIncompatible, "-c", codexAgentsKeyOff, "features", "list")
	return err == nil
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

// batchOptions supplies settings shared by interactive and unattended work.
// The batch adapters already provide the model and native sandbox options.
func (o LaunchOptions) batchOptions(adapter string) ([]string, error) {
	approval := o.Approval
	o.Approval = ""
	args, err := o.args(adapter)
	if err == nil && approval != "" {
		args = append(args, "-c", "approval_policy="+strconv.Quote(approval))
	}
	return args, err
}

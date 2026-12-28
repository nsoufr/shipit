package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/mcp"
)

// A path a person may have: a space, quotes, a backslash, an equals sign, a
// dollar, a tab, a newline, DEL and text outside ASCII.
const hostilePath = "/opt/ship it/\"q\" 'a'\\b=c$HOME\t\n\x7f/ação 日本/shipit"

const (
	serverProject = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	serverTask    = "0123456789abcdef0123456789abcdef"
)

func cardServer(run bool) CardServer {
	return CardServer{Executable: hostilePath, ConfigDir: filepath.Dir(hostilePath) + "/con fig", RuntimeDir: filepath.Dir(hostilePath) + "/run time", Run: run,
		ProjectID: serverProject, TaskID: serverTask, Actor: "shipit-build"}
}

func serverCommand(scope string) []string {
	return []string{"--config-dir", filepath.Dir(hostilePath) + "/con fig", "--runtime-dir", filepath.Dir(hostilePath) + "/run time", "mcp", "--scope", scope,
		"--project-id", serverProject, "--task-id", serverTask, "--actor", "shipit-build"}
}

// claudeRegistration decodes the one --mcp-config argument of args.
func claudeRegistration(t *testing.T, args []string) (string, []string) {
	t.Helper()
	var found []string
	for _, arg := range args {
		if value, ok := strings.CutPrefix(arg, "--mcp-config="); ok {
			found = append(found, value)
		}
		if arg == "--mcp-config" || arg == "--strict-mcp-config" {
			t.Fatalf("detached or strict registration in %q", args)
		}
	}
	var config struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
			Env     any      `json:"env"`
		} `json:"mcpServers"`
	}
	if len(found) != 1 || strings.ContainsAny(found[0], "\n\r") || json.Unmarshal([]byte(found[0]), &config) != nil ||
		len(config.Servers) != 1 || config.Servers["shipit"].Env != nil {
		t.Fatalf("registration %q", found)
	}
	return config.Servers["shipit"].Command, config.Servers["shipit"].Args
}

// codexRegistration decodes the -c mcp_servers.shipit.* overrides of args.
// The TOML Shipit writes for a string or a list of strings is JSON too.
func codexRegistration(t *testing.T, args []string) map[string]any {
	t.Helper()
	settings := make(map[string]any)
	for i, arg := range args {
		key, value, _ := strings.Cut(arg, "=")
		name, ok := strings.CutPrefix(key, "mcp_servers.shipit.")
		if !ok {
			if strings.Contains(arg, "mcp_servers") {
				t.Fatalf("another server setting %q", arg)
			}
			continue
		}
		var decoded any
		if i == 0 || args[i-1] != "-c" || json.Unmarshal([]byte(value), &decoded) != nil || settings[name] != nil ||
			strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			t.Fatalf("override %q after %q", arg, args[max(i-1, 0)])
		}
		settings[name] = decoded
	}
	return settings
}

func stringList(value any) []string {
	items, _ := value.([]any)
	list := make([]string, 0, len(items))
	for _, item := range items {
		text, _ := item.(string)
		list = append(list, text)
	}
	return list
}

func TestTask82ClaudeSessionRegistration(t *testing.T) {
	bin, work := fakeHarnesses(t), t.TempDir()
	const prompt = "/shipit-shape Shipit task x"
	launch := LaunchOptions{Model: "opus", AddDirs: []string{"/a"}, MCP: cardServer(false)}
	dispatched, err := DispatchCommand("claude", work, prompt, "", false, launch)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := ResumeCommand("claude", work, testNativeID, false, launch)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args, operands []string
	}{"dispatch": {dispatched.Args, []string{prompt}}, "resume": {resumed.Args, []string{"--resume", testNativeID}}} {
		command, arguments := claudeRegistration(t, c.args)
		if command != hostilePath || !slices.Equal(arguments, serverCommand("session")) {
			t.Fatalf("%s registers %q %q", name, command, arguments)
		}
		// The registration is one attached argument before the operands,
		// and a session is told to approve nothing.
		if c.args[0] != filepath.Join(bin, "claude") || !strings.HasPrefix(c.args[1], "--mcp-config={") ||
			!slices.Equal(c.args[2:], slices.Concat([]string{"--add-dir=/a", "--model", "opus"}, c.operands)) ||
			slices.ContainsFunc(c.args, func(arg string) bool {
				return strings.Contains(arg, "allowedTools") || strings.Contains(arg, "CREDENTIAL")
			}) {
			t.Fatalf("%s runs %q", name, c.args)
		}
	}
	// Without the server no command line changes.
	cmd, err := DispatchCommand("claude", work, prompt, "", false, LaunchOptions{Model: "opus"})
	launched(t, cmd, err, work, filepath.Join(bin, "claude"), "--model", "opus", prompt)
}

func TestTask82CodexSessionRegistration(t *testing.T) {
	bin, work := fakeHarnesses(t), t.TempDir()
	launch := LaunchOptions{Model: "gpt-x", MCP: cardServer(false)}
	cmd, err := DispatchCommand("codex", work, "prompt", "", true, launch)
	if err != nil {
		t.Fatal(err)
	}
	settings := codexRegistration(t, cmd.Args)
	if len(settings) != 2 || settings["command"] != hostilePath || !slices.Equal(stringList(settings["args"]), serverCommand("session")) {
		t.Fatalf("dispatch registers %v", settings)
	}
	if cmd.Args[0] != filepath.Join(bin, "codex") || !slices.Equal(cmd.Args[1:3], []string{"-c", codexAgentsKeyOff}) ||
		!slices.Equal(cmd.Args[len(cmd.Args)-3:], []string{"-m", "gpt-x", "prompt"}) || len(cmd.Args) != 10 {
		t.Fatalf("dispatch runs %q", cmd.Args)
	}
	cmd, err = ResumeCommand("codex", work, testNativeID, false, launch)
	if err != nil {
		t.Fatal(err)
	}
	if settings := codexRegistration(t, cmd.Args); len(settings) != 2 || settings["command"] != hostilePath || cmd.Args[1] != "resume" {
		t.Fatalf("resume registers %v in %q", settings, cmd.Args)
	}
	// Without the server no command line changes.
	cmd, err = DispatchCommand("codex", work, "prompt", "", false, LaunchOptions{Model: "gpt-x"})
	launched(t, cmd, err, work, filepath.Join(bin, "codex"), "-m", "gpt-x", "prompt")
}

func TestTask82RunRegistration(t *testing.T) {
	run := LaunchOptions{Effort: "high", MCP: cardServer(true)}
	wantRun := func(t *testing.T, args []string) {
		t.Helper()
		settings := codexRegistration(t, args)
		if len(settings) != 5 || settings["command"] != hostilePath || !slices.Equal(stringList(settings["args"]), serverCommand("run")) ||
			!slices.Equal(stringList(settings["env_vars"]), []string{"SHIPIT_FLOW_CREDENTIAL"}) || settings["required"] != true ||
			settings["default_tools_approval_mode"] != "approve" {
			t.Fatalf("run registers %v", settings)
		}
	}
	// A headless Codex run and a managed interactive one.
	invocation, err := (Codex{path: "/fixture/codex"}).Invocation(CodexRequest{Options: run, SkillPrompt: true, Prompt: "test", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	wantRun(t, invocation.Args)
	if invocation.Args[0] != "exec" || invocation.Args[len(invocation.Args)-1] != "-" {
		t.Fatalf("headless Codex runs %q", invocation.Args)
	}
	path := harnessOnPath(t, "codex", "exit 0\n")
	cmd, err := ManagedCodexCommand(path, t.TempDir(), "prompt", run)
	if err != nil {
		t.Fatal(err)
	}
	wantRun(t, cmd.Args)
	if cmd.Args[1] != "--no-daemon" || cmd.Args[len(cmd.Args)-1] != "prompt" {
		t.Fatalf("managed Codex runs %q", cmd.Args)
	}
	// A headless Claude run preapproves each tool by name and nothing else.
	claude, err := (Claude{path: "/fixture/claude", mcpConfig: true}).Invocation(ClaudeRequest{Options: run, SkillPrompt: true, Prompt: "test", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	command, arguments := claudeRegistration(t, claude.Args)
	var allowed []string
	for _, arg := range claude.Args {
		if tool, ok := strings.CutPrefix(arg, "--allowedTools=mcp__shipit__"); ok {
			allowed = append(allowed, tool)
		} else if strings.Contains(arg, "allowedTools") {
			t.Fatalf("another approval %q", arg)
		}
	}
	if command != hostilePath || !slices.Equal(arguments, serverCommand("run")) || !slices.Equal(allowed, mcp.CardTools()) || len(allowed) != 11 {
		t.Fatalf("headless Claude registers %q %q and approves %q", command, arguments, allowed)
	}
	// The credential is never an argument, and neither is its name for Claude.
	for _, args := range [][]string{invocation.Args, cmd.Args, claude.Args} {
		for _, arg := range args {
			if strings.Contains(arg, "CREDENTIAL") && arg != `mcp_servers.shipit.env_vars=["SHIPIT_FLOW_CREDENTIAL"]` {
				t.Fatalf("credential in argument %q", arg)
			}
		}
	}
	// A Claude Code whose help does not offer --mcp-config is refused.
	_, err = (Claude{path: "/fixture/claude"}).Invocation(ClaudeRequest{Options: run, SkillPrompt: true, Prompt: "test", Timeout: time.Second})
	if !errors.Is(err, ErrClaudeMCPConfig) {
		t.Fatalf("a Claude Code without --mcp-config: %v", err)
	}
	if _, err := (Claude{path: "/fixture/claude"}).Invocation(ClaudeRequest{SkillPrompt: true, Prompt: "test", Timeout: time.Second}); err != nil {
		t.Fatalf("without the server: %v", err)
	}
}

func TestTask82RegistrationRefusesWhatItCannotEncode(t *testing.T) {
	fakeHarnesses(t)
	work := t.TempDir()
	for name, change := range map[string]func(*CardServer){
		"relative executable": func(s *CardServer) { s.Executable = "shipit" },
		"no executable":       func(s *CardServer) { s.Executable = "" },
		"executable with NUL": func(s *CardServer) { s.Executable = "/bin/ship\x00it" },
		"executable not text": func(s *CardServer) { s.Executable = "/bin/ship\xffit" },
		"relative config":     func(s *CardServer) { s.ConfigDir = "config" },
		"config not text":     func(s *CardServer) { s.ConfigDir = "/config\xff" },
		"config with NUL":     func(s *CardServer) { s.ConfigDir = "/config\x00" },
		"relative runtime":    func(s *CardServer) { s.RuntimeDir = "run" },
		"runtime not text":    func(s *CardServer) { s.RuntimeDir = "/run\xff" },
		"runtime with NUL":    func(s *CardServer) { s.RuntimeDir = "/run\x00" },
		"no project":          func(s *CardServer) { s.ProjectID = "" },
		"no task":             func(s *CardServer) { s.TaskID = "" },
		"no actor":            func(s *CardServer) { s.Actor = "" },
		"actor not text":      func(s *CardServer) { s.Actor = "a\xffb" },
		"project as option":   func(s *CardServer) { s.ProjectID = "--scope" },
		"task with NUL":       func(s *CardServer) { s.TaskID = "a\x00" },
	} {
		server := cardServer(false)
		change(&server)
		for _, adapter := range []string{"claude", "codex"} {
			// The refusal says that it is the server's, and is still one of
			// a launch the harness cannot take.
			if _, err := DispatchCommand(adapter, work, "prompt", "", false, LaunchOptions{MCP: server}); !errors.Is(err, ErrCardServer) || !errors.Is(err, ErrNativeIncompatible) {
				t.Errorf("%s for %s: %v", name, adapter, err)
			}
		}
		if err := server.Check(); !errors.Is(err, ErrCardServer) {
			t.Errorf("%s: Check = %v", name, err)
		}
	}
	if err := errors.Join(cardServer(true).Check(), cardServer(false).Check(), CardServer{}.Check()); err != nil {
		t.Fatalf("Check of servers that can be registered, and of none: %v", err)
	}
	// A server without a directory leaves the server its own default.
	server := cardServer(false)
	server.RuntimeDir = ""
	cmd, err := DispatchCommand("claude", work, "prompt", "", false, LaunchOptions{MCP: server})
	if err != nil {
		t.Fatal(err)
	}
	if _, arguments := claudeRegistration(t, cmd.Args); !slices.Equal(arguments, slices.Concat(serverCommand("session")[:2], serverCommand("session")[4:])) {
		t.Fatalf("without a runtime directory: %q", arguments)
	}
	server.ConfigDir = ""
	if cmd, err = DispatchCommand("claude", work, "prompt", "", false, LaunchOptions{MCP: server}); err != nil {
		t.Fatal(err)
	}
	if _, arguments := claudeRegistration(t, cmd.Args); !slices.Equal(arguments, serverCommand("session")[4:]) {
		t.Fatalf("without a directory: %q", arguments)
	}
}

func TestTask82TOMLStrings(t *testing.T) {
	for text, want := range map[string]string{
		"":             `""`,
		"plain":        `"plain"`,
		`a"b\c`:        `"a\"b\\c"`,
		"tab\tnl\n":    `"tab\u0009nl\u000A"`,
		"\x00\x1f\x7f": `"\u0000\u001F\u007F"`,
		"ação 日本 🚢":    `"ação 日本 🚢"`,
		"a = 'b' #c":   `"a = 'b' #c"`,
	} {
		if got := tomlString(text); got != want {
			t.Errorf("%q = %s, want %s", text, got, want)
		}
	}
	if got := tomlStrings([]string{"a", `b"`}); got != `["a","b\""]` {
		t.Fatalf("list = %s", got)
	}
	if got := tomlStrings(nil); got != `[]` {
		t.Fatalf("empty list = %s", got)
	}
}

func TestTask82ClaudeHelpDecidesWhetherItTakesTheServer(t *testing.T) {
	const offered = "  --mcp-config <configs...>    Load MCP servers from JSON files or strings (space-separated)\n"
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if ClaudeMCPConfigSupported(t.Context()) {
		t.Fatal("no claude on PATH")
	}
	for _, c := range []struct {
		version, help string
		want          bool
	}{
		{"2.1.341 (Claude Code)", claudeFixtureHelp + offered, true},
		{"2.1.341 (Claude Code)", claudeFixtureHelp, false},
		{"2.1.341 (Claude Code)", claudeFixtureHelp + "  --strict-mcp-config          Only use MCP servers from --mcp-config\n", false},
		{"2.1.336 (Claude Code)", claudeFixtureHelp + offered, false},
	} {
		path := claudeProbeFixture(t, c.version, c.help)
		if err := os.Symlink(path, filepath.Join(bin, "claude")); err != nil {
			t.Fatal(err)
		}
		if got := ClaudeMCPConfigSupported(t.Context()); got != c.want {
			t.Errorf("%s with %d bytes of help: %v", c.version, len(c.help), got)
		}
		if err := os.Remove(filepath.Join(bin, "claude")); err != nil {
			t.Fatal(err)
		}
		adapter, err := DiscoverClaude(t.Context(), path)
		if err != nil {
			continue
		}
		_, err = adapter.Invocation(ClaudeRequest{Options: LaunchOptions{MCP: cardServer(true)}, SkillPrompt: true, Prompt: "test", Timeout: time.Second})
		if c.want != (err == nil) || !c.want && !errors.Is(err, ErrClaudeMCPConfig) {
			t.Errorf("discovered %s: %v", c.version, err)
		}
	}
}

package harness

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func fakeHarnesses(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("FIXTURE_PERSON", "kept")
	t.Setenv("CLAUDE_CODE_DISABLE_AGENT_VIEW", "0")
	return bin
}

// launched checks what a person session runs: claude always with its agent
// view off, whatever the person's environment says, and codex with the
// person's value. Neither has background tasks turned off, and the rest of
// the environment is the person's.
func launched(t *testing.T, cmd *exec.Cmd, err error, dir string, args ...string) {
	t.Helper()
	if err != nil || !reflect.DeepEqual(cmd.Args, args) || cmd.Dir != dir || !slices.Contains(cmd.Env, "FIXTURE_PERSON=kept") {
		t.Fatalf("launched %q in %q: %v", cmd.Args, cmd.Dir, err)
	}
	var view []string
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "CLAUDE_CODE_DISABLE_AGENT_VIEW=") {
			view = append(view, kv)
		}
	}
	want := []string{"CLAUDE_CODE_DISABLE_AGENT_VIEW=0"}
	if filepath.Base(args[0]) == "claude" {
		want = []string{"CLAUDE_CODE_DISABLE_AGENT_VIEW=1"}
	}
	if !reflect.DeepEqual(view, want) || slices.ContainsFunc(cmd.Env, func(kv string) bool {
		return strings.HasPrefix(kv, "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=")
	}) {
		t.Fatalf("%s environment %q", args[0], cmd.Env)
	}
}

func TestDispatchCommandPassesThePromptAsOneOperand(t *testing.T) {
	bin, work := fakeHarnesses(t), t.TempDir()
	const prompt = "/shipit-investigate Shipit task 'x'; $(touch nope) `id`"
	claude, codex := filepath.Join(bin, "claude"), filepath.Join(bin, "codex")
	for _, keysOff := range []bool{false, true} {
		cmd, err := DispatchCommand("claude", work, prompt, "", keysOff, LaunchOptions{})
		launched(t, cmd, err, work, claude, prompt)
	}
	cmd, err := DispatchCommand("codex", work, prompt, "", false, LaunchOptions{})
	launched(t, cmd, err, work, codex, prompt)
	cmd, err = DispatchCommand("codex", work, prompt, "", true, LaunchOptions{})
	launched(t, cmd, err, work, codex, "-c", "tui.keymap.global.open_agents=[]", prompt)
	for _, c := range []struct {
		adapter, dir, prompt string
		want                 error
	}{
		{"other", work, prompt, ErrNativeIncompatible},
		{"claude", "relative", prompt, ErrNativeIncompatible},
		{"claude", work, "", ErrNativeIncompatible},
		{"claude", work, "--dangerously-skip-permissions", ErrNativeIncompatible},
	} {
		if _, err := DispatchCommand(c.adapter, c.dir, c.prompt, "", false, LaunchOptions{}); !errors.Is(err, c.want) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := DispatchCommand("codex", work, prompt, "", true, LaunchOptions{}); !errors.Is(err, ErrNativeUnavailable) {
		t.Fatalf("missing executable: %v", err)
	}
}

func TestDispatchCommandNamesANewClaudeConversation(t *testing.T) {
	bin, work := fakeHarnesses(t), t.TempDir()
	id := NewSessionID()
	if NativeSessionID(id) != id || id[14] != '4' || NewSessionID() == id {
		t.Fatalf("session ID %q", id)
	}
	cmd, err := DispatchCommand("claude", work, "Shipit task x", id, true, LaunchOptions{})
	launched(t, cmd, err, work, filepath.Join(bin, "claude"), "--session-id", id, "Shipit task x")
	for _, c := range []struct{ adapter, id string }{{"codex", id}, {"claude", "latest"}, {"claude", "0199A213-81C0-7800-8AA1-BBAB2A035A53"}} {
		if _, err := DispatchCommand(c.adapter, work, "prompt", c.id, false, LaunchOptions{}); !errors.Is(err, ErrNativeIncompatible) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
}

func TestResumeCommandReopensOneConversationInItsDirectory(t *testing.T) {
	bin, work := fakeHarnesses(t), t.TempDir()
	claude, codex := filepath.Join(bin, "claude"), filepath.Join(bin, "codex")
	for _, keysOff := range []bool{false, true} {
		cmd, err := ResumeCommand("claude", work, testNativeID, keysOff, LaunchOptions{})
		launched(t, cmd, err, work, claude, "--resume", testNativeID)
	}
	cmd, err := ResumeCommand("codex", work, testNativeID, false, LaunchOptions{})
	launched(t, cmd, err, work, codex, "resume", testNativeID)
	// The override follows the subcommand, whose options include -c.
	cmd, err = ResumeCommand("codex", work, testNativeID, true, LaunchOptions{})
	launched(t, cmd, err, work, codex, "resume", "-c", "tui.keymap.global.open_agents=[]", testNativeID)
	for _, c := range []struct{ adapter, dir, id string }{{"other", work, testNativeID}, {"claude", "relative", testNativeID},
		{"codex", work, ""}, {"codex", work, "--last"}} {
		if _, err := ResumeCommand(c.adapter, c.dir, c.id, false, LaunchOptions{}); !errors.Is(err, ErrNativeIncompatible) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := ResumeCommand("codex", work, testNativeID, true, LaunchOptions{}); !errors.Is(err, ErrNativeUnavailable) {
		t.Fatalf("missing executable: %v", err)
	}
}

// Launch settings become each harness's own options, before the operands of
// every launch kind: Claude's variadic --add-dir attached with = so it
// cannot take the prompt, and Codex's after its subcommand and keymap.
func TestLaunchOptionsPrecedeTheOperands(t *testing.T) {
	bin, work := fakeHarnesses(t), t.TempDir()
	claude, codex := filepath.Join(bin, "claude"), filepath.Join(bin, "codex")
	full := LaunchOptions{Model: "opus", Effort: "high", Permission: "plan", AddDirs: []string{"/a", "/b c"}}
	claudeOptions := []string{"--add-dir=/a", "--add-dir=/b c", "--model", "opus", "--effort", "high", "--permission-mode", "plan"}
	cmd, err := DispatchCommand("claude", work, "prompt", testNativeID, false, full)
	launched(t, cmd, err, work, slices.Concat([]string{claude}, claudeOptions, []string{"--session-id", testNativeID, "prompt"})...)
	cmd, err = ResumeCommand("claude", work, testNativeID, false, full)
	launched(t, cmd, err, work, slices.Concat([]string{claude}, claudeOptions, []string{"--resume", testNativeID})...)
	cmd, err = DispatchCommand("claude", work, "prompt", "", false, LaunchOptions{Effort: "max"})
	launched(t, cmd, err, work, claude, "--effort", "max", "prompt")

	full = LaunchOptions{Model: "gpt-x", Effort: "xhigh", Sandbox: "workspace-write", Approval: "on-request", AddDirs: []string{"/a", "/b"}}
	codexOptions := []string{"-m", "gpt-x", "-c", `model_reasoning_effort="xhigh"`, "--sandbox=workspace-write", "-a", "on-request",
		"--add-dir", "/a", "--add-dir", "/b"}
	keys := []string{"-c", "tui.keymap.global.open_agents=[]"}
	cmd, err = DispatchCommand("codex", work, "prompt", "", true, full)
	launched(t, cmd, err, work, slices.Concat([]string{codex}, keys, codexOptions, []string{"prompt"})...)
	cmd, err = ResumeCommand("codex", work, testNativeID, true, full)
	launched(t, cmd, err, work, slices.Concat([]string{codex, "resume"}, keys, codexOptions, []string{testNativeID})...)
	cmd, err = ResumeCommand("codex", work, testNativeID, false, LaunchOptions{Sandbox: "read-only"})
	launched(t, cmd, err, work, codex, "resume", "--sandbox=read-only", testNativeID)

	// Values that could read as options, and relative directories, are refused.
	for _, bad := range []LaunchOptions{{Model: "--dangerously-skip-permissions"}, {Effort: "-x"}, {Permission: "-p"},
		{Sandbox: "-s"}, {Approval: "-a"}, {AddDirs: []string{"relative"}}} {
		if _, err := DispatchCommand("codex", work, "prompt", "", false, bad); !errors.Is(err, ErrNativeIncompatible) {
			t.Fatalf("%+v: %v", bad, err)
		}
		if _, err := ResumeCommand("claude", work, testNativeID, false, bad); !errors.Is(err, ErrNativeIncompatible) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
}

// The verified Codex release takes the override; any other must load its
// configuration with it, without starting a session. The probes see the
// person's environment, which names the configuration.
func TestCodexAgentsKeyOffNeedsTheVerifiedReleaseOrAnAcceptedOverride(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if CodexAgentsKeyOffSupported(t.Context()) {
		t.Fatal("no codex on PATH")
	}
	log, home := filepath.Join(bin, "probes"), filepath.Join(bin, "codex-home")
	t.Setenv("CODEX_HOME", home)
	codex := func(script string) {
		t.Helper()
		_ = os.Remove(log)
		if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\necho \"$CODEX_HOME|$*\" >> '"+log+"'\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	probes := func() string {
		data, _ := os.ReadFile(log)
		return string(data)
	}
	version := home + "|--version\n"
	override := home + "|-c tui.keymap.global.open_agents=[] features list\n"
	accepts := `[ "$*" = "-c tui.keymap.global.open_agents=[] features list" ] && exit 0; exit 1`
	for _, c := range []struct {
		version, probe string
		want           bool
		probes         string
	}{
		{"echo 'codex-cli 0.174.0'", "exit 1", true, version},
		{"echo 'codex-cli 0.175.0'", accepts, true, version + override},
		{"echo 'codex-cli 0.175.0'", "echo 'failed to load bootstrap configuration' >&2; exit 1", false, version + override},
		// A version probe that fails still lets the override probe decide.
		{"exit 9", accepts, true, version + override},
		{"exit 9", "exit 1", false, version + override},
	} {
		codex("if [ \"$1\" = --version ]; then " + c.version + "; exit $?; fi\n" + c.probe + "\n")
		if got := CodexAgentsKeyOffSupported(t.Context()); got != c.want || probes() != c.probes {
			t.Fatalf("%+v: %v after %q", c, got, probes())
		}
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the probes wrote Codex's configuration directory: %v", err)
	}
}

// The daemon runs these probes for a dispatch. The harness binary gets
// what a session gets: none of the SHIPIT_ variables the daemon reads for
// itself, such as a run credential or a released-build token, and the
// directory overrides.
func TestTask76ReviewProbesKeepShipitsVariablesFromTheHarness(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("SHIPIT_FLOW_CREDENTIAL", "run-credential")
	t.Setenv("SHIPIT_BUILD_TOKEN_FIXTURE", "build-secret")
	t.Setenv("SHIPIT_TODOIST_OAUTH_FIXTURE", "fixture")
	t.Setenv("SHIPIT_CODEX_HOME", "/codex/home")
	t.Setenv("SHIPIT_CLAUDE_CONFIG_DIR", "/claude/config")
	t.Setenv("TASK76_SHELL", "kept")
	record := "#!/bin/sh\n{ echo \"probe $*\"; /usr/bin/env; } >> \"$0.env\"\n"
	for name, script := range map[string]string{
		"codex": record + "[ \"$1\" = --version ] && echo 'codex-cli 0.175.0'\nexit 0\n",
		"claude": record + "if [ \"$1\" = --version ]; then echo '2.1.341 (Claude Code)'; exit 0; fi\n" +
			"printf '%s\\n' 'Usage: claude [options] [prompt]' '  --session-id <uuid>  Use a specific session ID' '  -r, --resume [value]  Resume'\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if !CodexAgentsKeyOffSupported(t.Context()) || !ClaudeSessionIDSupported(t.Context()) {
		t.Fatal("the fixture harnesses were not probed")
	}
	for name, probes := range map[string]int{"codex": 2, "claude": 2} {
		data, err := os.ReadFile(filepath.Join(bin, name+".env"))
		if err != nil {
			t.Fatal(err)
		}
		seen := string(data)
		if strings.Count(seen, "probe ") != probes {
			t.Fatalf("%s was probed %d times:\n%s", name, strings.Count(seen, "probe "), seen)
		}
		for line := range strings.Lines(seen) {
			key, _, _ := strings.Cut(line, "=")
			if strings.HasPrefix(key, "SHIPIT_") && key != "SHIPIT_CODEX_HOME" && key != "SHIPIT_CLAUDE_CONFIG_DIR" {
				t.Errorf("the %s probe was given %q", name, strings.TrimSpace(line))
			}
		}
	}
	// Codex's probes read the configuration the session will, so they
	// keep the rest of the environment.
	if data, _ := os.ReadFile(filepath.Join(bin, "codex.env")); strings.Count(string(data), "TASK76_SHELL=kept\n") != 2 ||
		strings.Count(string(data), "SHIPIT_CODEX_HOME=/codex/home\n") != 2 {
		t.Fatalf("the codex probe's environment:\n%s", data)
	}
}

func TestClaudeSessionIDSupportNeedsACompatibleReleaseThatOffersIt(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if ClaudeSessionIDSupported(t.Context()) {
		t.Fatal("no claude on PATH")
	}
	claude := func(script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	offered := `printf '%s\n' 'Usage: claude [options]' '  --session-id <uuid>   Use a specific session ID' '  -r, --resume [value]  Resume'`
	for _, c := range []struct {
		version, help string
		want          bool
	}{
		{"2.1.341 (Claude Code)", offered, true},
		{"2.1.336 (Claude Code)", offered, false},
		{"3.0.0 (Claude Code)", offered, false},
		{"2.1.341 (Claude Code)", `echo '  -r, --resume [value]  Resume'`, false},
		// A help probe that fails says nothing about the option.
		{"2.1.341 (Claude Code)", `echo '  --session-id <uuid>'; exit 4`, false},
	} {
		claude("if [ \"$1\" = --version ]; then echo '" + c.version + "'; exit 0; fi\n" + c.help + "\n")
		if got := ClaudeSessionIDSupported(t.Context()); got != c.want {
			t.Fatalf("%+v: %v", c, got)
		}
	}
	// A version probe that fails is not a compatible release.
	claude("exit 9\n")
	if ClaudeSessionIDSupported(t.Context()) {
		t.Fatal("failed version probe")
	}
}

func TestAutopilotBatchRejectsRelativeExtraDirectory(t *testing.T) {
	options := LaunchOptions{AddDirs: []string{"relative"}}
	_, err := (Codex{path: "/fixture/codex"}).Invocation(CodexRequest{Options: options, SkillPrompt: true, Prompt: "test", Timeout: time.Second})
	if !errors.Is(err, ErrNativeIncompatible) {
		t.Fatalf("Codex accepted a relative batch directory: %v", err)
	}
	_, err = (Claude{path: "/fixture/claude"}).Invocation(ClaudeRequest{Options: options, SkillPrompt: true, Prompt: "test", Timeout: time.Second})
	if !errors.Is(err, ErrNativeIncompatible) {
		t.Fatalf("Claude accepted a relative batch directory: %v", err)
	}
}

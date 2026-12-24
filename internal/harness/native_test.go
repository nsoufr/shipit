package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const testNativeID = "0199a213-81c0-7800-8aa1-bbab2a035a53"

func TestNativeCommandClaude(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claude fixture")
	const fixture = `#!/bin/sh
set -eu
case "$*" in
--version) printf '2.1.341 (Claude Code)\n';;
--help) printf '%s\n' 'Usage: claude [options] [command] [prompt]' '  -r, --resume [value]          Resume by session ID' '  --permission-mode <mode>       Mode (choices: "manual", "plan")';;
*) exit 99 ;;
esac
`
	if err := os.WriteFile(path, []byte(fixture), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sample-unused-key")
	t.Setenv("TERM", "daemon-terminal-ignored")
	t.Setenv("CLAUDE_CODE_DISABLE_AGENT_VIEW", "0")
	cmd, err := NativeCommand(t.Context(), "claude", path, testNativeID, dir, "xterm")
	if err != nil {
		t.Fatal(err)
	}
	env := cmd.Environ()
	if !reflect.DeepEqual(cmd.Args, []string{path, "--resume", testNativeID, "--permission-mode", "manual"}) ||
		cmd.Dir != dir || !slices.Contains(env, "TERM=xterm") || !slices.Contains(env, "HOME="+os.Getenv("HOME")) ||
		!slices.Contains(env, "CLAUDE_CODE_DISABLE_AGENT_VIEW=1") || !slices.Contains(env, "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1") ||
		slices.ContainsFunc(env, func(s string) bool {
			return strings.HasPrefix(s, "ANTHROPIC_API_KEY=") || s == "TERM=daemon-terminal-ignored" || s == "CLAUDE_CODE_DISABLE_AGENT_VIEW=0"
		}) {
		t.Fatal("unexpected exact native argument or environment policy")
	}
}

func TestNativeCommandCompatibility(t *testing.T) {
	dir := t.TempDir()
	executable := func(name, script string) string {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
		return file
	}
	for _, tc := range []struct {
		name, adapter, path, id, dir, terminal string
		want                                   error
	}{
		{"unknown adapter", "other", "", testNativeID, dir, "xterm", ErrNativeIncompatible},
		{"invalid session", "codex", "", "latest", dir, "xterm", ErrNativeIncompatible},
		{"empty session", "codex", "", "", dir, "xterm", ErrNativeIncompatible},
		{"non-absolute workspace", "codex", "", testNativeID, "relative", "xterm", ErrNativeIncompatible},
		{"unsafe TERM", "claude", "", testNativeID, dir, "a b", ErrNativeIncompatible},
		{"relative override", "codex", "fixture", testNativeID, dir, "xterm", ErrNativeUnavailable},
		{"missing executable", "codex", dir + "/missing", testNativeID, dir, "xterm", ErrNativeUnavailable},
		{"version probe exit", "codex", executable("bad-version-probe", "exit 9\n"), testNativeID, dir, "xterm", ErrNativeIncompatible},
		{"help probe exit", "codex", executable("bad-help-probe", `if [ "$1" = --version ]; then echo 'codex-cli 0.174.0'; else exit 8; fi`), testNativeID, dir, "xterm", ErrNativeIncompatible},
		{"codex unsupported version", "codex", executable("old-codex", "echo 'codex-cli 0.173.0'\n"), testNativeID, dir, "xterm", ErrNativeIncompatible},
		{"codex lacks standalone resume", "codex", executable("bad-codex-help", `if [ "$1" = --version ]; then echo 'codex-cli 0.174.0'; else echo 'Usage: codex resume [OPTIONS] [SESSION_ID]'; fi`), testNativeID, dir, "xterm", ErrNativeIncompatible},
		{"claude wrong version", "claude", executable("old-claude", "echo '2.1.336 (Claude Code)'\n"), testNativeID, dir, "xterm", ErrNativeIncompatible},
		{"claude other major", "claude", executable("major-claude", "echo '3.0.0 (Claude Code)'\n"), testNativeID, dir, "xterm", ErrNativeIncompatible},
		{"claude malformed version", "claude", executable("odd-claude", "echo '2.1.341'\n"), testNativeID, dir, "xterm", ErrNativeIncompatible},
		{"claude lacks manual choice", "claude", executable("bad-claude-help", `if [ "$1" = --version ]; then echo '2.1.337 (Claude Code)'; else printf '%s\n' '  --resume [value] Resume by session ID' '  --permission-mode <mode> (choices: "plan")'; fi`), testNativeID, dir, "xterm", ErrNativeIncompatible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := NativeCommand(t.Context(), tc.adapter, tc.path, tc.id, tc.dir, tc.terminal)
			if cmd != nil || !errors.Is(err, tc.want) {
				t.Fatalf("command=%v error=%v, want %v", cmd, err, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NativeCommand(ctx, "codex", "/bin/sh", testNativeID, dir, "xterm"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe = %v", err)
	}
}

// A Codex release at or after the reference reopens a conversation when its
// own help offers the exact interface Shipit uses. There is no ceiling.
func TestTask78NativeCodexReleases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "codex")
	// The help of codex-cli 0.179.0, shortened to its layout.
	const help = `Resume a previous interactive session (picker by default; use --last to continue the most recent)

Usage: codex resume [OPTIONS] [SESSION_ID] [PROMPT]

Options:
      --last
          Continue the most recent session without showing the picker
      --no-daemon
          Run with an embedded app server
  -C, --cd <DIR>
          Tell the agent to use the specified directory as its working root
`
	for _, tc := range []struct {
		name, version, help string
		want                bool
	}{
		{"reference", "codex-cli 0.174.0", help, true},
		{"patch", "codex-cli 0.174.1", help, true},
		{"the user's", "codex-cli 0.179.0", help, true},
		{"numeric order", "codex-cli 0.1000.0", help, true},
		{"next major", "codex-cli 1.0.0", help, true},
		{"later prerelease", "codex-cli 0.180.0-alpha.2", help, true},
		{"build metadata", "codex-cli 0.174.0+build-7", help, true},
		{"older", "codex-cli 0.173.9", help, false},
		{"much older", "codex-cli 0.99.0", help, false},
		{"prerelease of the reference", "codex-cli 0.174.0-rc.1", help, false},
		{"other banner", "codex 0.179.0", help, false},
		{"two numbers", "codex-cli 0.179", help, false},
		{"two lines", "codex-cli 0.179.0\ncodex-cli 0.179.0", help, false},
		{"no version", "", help, false},
		{"no session operand", "codex-cli 0.179.0", strings.Replace(help, "[SESSION_ID]", "[NAME]", 1), false},
		{"no daemon option", "codex-cli 0.179.0", strings.Replace(help, "--no-daemon", "--embedded", 1), false},
		{"no directory option", "codex-cli 0.179.0", strings.Replace(help, "--cd ", "--workdir ", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := "#!/bin/sh\ncase \"$*\" in\n--version) printf '%s\\n' '" + tc.version + "';;\n" +
				"'resume --help') /bin/cat <<'HELP'\n" + tc.help + "HELP\n;;\n*) exit 99;;\nesac\n"
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cmd, err := NativeCommand(t.Context(), "codex", path, testNativeID, dir, "xterm")
			if !tc.want {
				if cmd != nil || !errors.Is(err, ErrNativeIncompatible) {
					t.Fatalf("command=%v error=%v, want a refusal", cmd, err)
				}
				return
			}
			if err != nil || !slices.Equal(cmd.Args, []string{path, "resume", "--no-daemon", "--cd", dir, testNativeID}) || cmd.Dir != dir {
				t.Fatalf("command=%v error=%v", cmd, err)
			}
		})
	}
}

func TestManagedCodexLaunchUsesNativeEnvironment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "codex")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	const unrelated = "SHIPIT_TEST_UNINHERITED=private-fixture"
	t.Setenv("SHIPIT_TEST_UNINHERITED", "private-fixture")
	profile := LaunchOptions{Model: "fixture-model", Effort: "high", Sandbox: "workspace-write", Approval: "never", AddDirs: []string{dir}}
	prompt := "Test task\nLiteral prompt"
	want := []string{path, "--no-daemon", "-m", "fixture-model", "-c", `model_reasoning_effort="high"`, "--sandbox=workspace-write", "-a", "never", "--add-dir", dir, prompt}
	for _, override := range []string{"", path} {
		cmd, err := ManagedCodexCommand(override, dir, prompt, profile)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(cmd.Args, want) || cmd.Dir != dir {
			t.Fatalf("managed Codex used args %q and directory %q, want %q in %q", cmd.Args, cmd.Dir, want, dir)
		}
		if slices.Contains(cmd.Env, unrelated) || !slices.Contains(cmd.Env, "PATH="+dir) {
			t.Fatal("managed Codex did not use the native CLI environment")
		}
		if home, ok := os.LookupEnv("CODEX_HOME"); ok && !slices.Contains(cmd.Env, "CODEX_HOME="+home) {
			t.Fatal("managed Codex did not preserve its native configuration directory")
		}
	}
	manual, err := personCommand("codex", dir, nil, profile, []string{prompt}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(manual.Env, unrelated) {
		t.Fatal("manual dispatch lost the person's environment")
	}
}

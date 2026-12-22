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

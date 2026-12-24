package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testNativeID = "0199a213-81c0-7800-8aa1-bbab2a035a53"

// harnessOnPath makes script the one harness on PATH and returns its path.
func harnessOnPath(t *testing.T, name, script string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return path
}

func TestTask81ResumeRunCommandClaude(t *testing.T) {
	dir := t.TempDir()
	path := harnessOnPath(t, "claude", `set -eu
case "$*" in
--version) printf '2.1.341 (Claude Code)\n';;
--help) printf '%s\n' 'Usage: claude [options] [command] [prompt]' '  -r, --resume [value]          Resume by session ID';;
*) exit 99 ;;
esac
`)
	// The person's own switches do not undo Shipit's.
	t.Setenv("CLAUDE_CODE_DISABLE_AGENT_VIEW", "0")
	t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "0")
	cmd, err := ResumeRunCommand(t.Context(), "claude", dir, testNativeID, LaunchOptions{Model: "opus", Permission: "plan"})
	if err != nil {
		t.Fatal(err)
	}
	var switches []string
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "CLAUDE_CODE_DISABLE_") {
			switches = append(switches, kv)
		}
	}
	slices.Sort(switches)
	if !slices.Equal(cmd.Args, []string{path, "--model", "opus", "--permission-mode", "plan", "--resume", testNativeID}) || cmd.Dir != dir ||
		!slices.Equal(switches, []string{"CLAUDE_CODE_DISABLE_AGENT_VIEW=1", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1"}) {
		t.Fatalf("args %q in %q with %q", cmd.Args, cmd.Dir, switches)
	}
	if _, err := ResumeRunCommand(t.Context(), "claude", dir, testNativeID, LaunchOptions{Model: "--resume"}); !errors.Is(err, ErrNativeIncompatible) {
		t.Fatalf("an option as a launch setting: %v", err)
	}
}

func TestTask81ResumeRunCommandRefusals(t *testing.T) {
	dir := t.TempDir()
	const codexVersion, claudeVersion = `if [ "$1" = --version ]; then echo 'codex-cli 0.174.0'; else `, `if [ "$1" = --version ]; then echo '2.1.341 (Claude Code)'; else `
	for _, tc := range []struct {
		name, adapter, script, id, dir string
		want                           error
	}{
		{"unknown adapter", "other", "", testNativeID, dir, ErrNativeIncompatible},
		{"invalid session", "codex", "", "latest", dir, ErrNativeIncompatible},
		{"empty session", "codex", "", "", dir, ErrNativeIncompatible},
		{"non-absolute workspace", "codex", "", testNativeID, "relative", ErrNativeIncompatible},
		{"missing executable", "codex", "", testNativeID, dir, ErrNativeUnavailable},
		{"version probe exit", "codex", "exit 9\n", testNativeID, dir, ErrNativeIncompatible},
		{"help probe exit", "codex", codexVersion + "exit 8; fi", testNativeID, dir, ErrNativeIncompatible},
		{"codex unsupported version", "codex", "echo 'codex-cli 0.173.0'\n", testNativeID, dir, ErrNativeIncompatible},
		{"codex lacks standalone resume", "codex", codexVersion + "echo 'Usage: codex resume [OPTIONS] [SESSION_ID]'; fi", testNativeID, dir, ErrNativeIncompatible},
		{"claude wrong version", "claude", "echo '2.1.336 (Claude Code)'\n", testNativeID, dir, ErrNativeIncompatible},
		{"claude other major", "claude", "echo '3.0.0 (Claude Code)'\n", testNativeID, dir, ErrNativeIncompatible},
		{"claude malformed version", "claude", "echo '2.1.341'\n", testNativeID, dir, ErrNativeIncompatible},
		{"claude resumes by name only", "claude", claudeVersion + "echo '  --resume [value] Resume by name'; fi", testNativeID, dir, ErrNativeIncompatible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.script == "" {
				t.Setenv("PATH", t.TempDir())
			} else {
				harnessOnPath(t, tc.adapter, tc.script)
			}
			cmd, err := ResumeRunCommand(t.Context(), tc.adapter, tc.dir, tc.id, LaunchOptions{})
			if cmd != nil || !errors.Is(err, tc.want) {
				t.Fatalf("command=%v error=%v, want %v", cmd, err, tc.want)
			}
		})
	}
	path := harnessOnPath(t, "codex", "exit 0\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ResumeRunCommand(ctx, "codex", dir, testNativeID, LaunchOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe = %v", err)
	}
	// An executable found through a relative PATH entry is not used.
	t.Chdir(filepath.Dir(path))
	t.Setenv("PATH", ".")
	if _, err := ResumeRunCommand(t.Context(), "codex", dir, testNativeID, LaunchOptions{}); !errors.Is(err, ErrNativeUnavailable) {
		t.Fatalf("relative PATH = %v", err)
	}
}

// A Codex release at or after the reference reopens a conversation when its
// own help offers the exact interface Shipit uses. There is no ceiling.
func TestTask78CodexReleasesReopenARun(t *testing.T) {
	dir := t.TempDir()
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
			// Every release here starts with the agents key unbound.
			path := harnessOnPath(t, "codex", "case \"$*\" in\n--version) printf '%s\\n' '"+tc.version+"';;\n"+
				"'resume --help') /bin/cat <<'HELP'\n"+tc.help+"HELP\n;;\n*features*) ;;\n*) exit 99;;\nesac\n")
			cmd, err := ResumeRunCommand(t.Context(), "codex", dir, testNativeID, LaunchOptions{Sandbox: "read-only"})
			if !tc.want {
				if cmd != nil || !errors.Is(err, ErrNativeIncompatible) {
					t.Fatalf("command=%v error=%v, want a refusal", cmd, err)
				}
				return
			}
			if err != nil || !slices.Equal(cmd.Args, []string{path, "resume", "--no-daemon", "--cd", dir,
				"-c", codexAgentsKeyOff, "--sandbox=read-only", testNativeID}) || cmd.Dir != dir {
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

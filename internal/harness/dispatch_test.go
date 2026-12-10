package harness

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDispatchCommandPassesThePromptAsOneOperand(t *testing.T) {
	bin, work := t.TempDir(), t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	const prompt = "/shipit-investigate Shipit task 'x'; $(touch nope) `id`"
	for _, adapter := range []string{"claude", "codex"} {
		cmd, err := DispatchCommand(adapter, work, prompt, "")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{filepath.Join(bin, adapter), prompt}; !reflect.DeepEqual(cmd.Args, want) || cmd.Dir != work || cmd.Env == nil {
			t.Fatalf("dispatch %q in %q", cmd.Args, cmd.Dir)
		}
	}
	for _, c := range []struct {
		adapter, dir, prompt string
		want                 error
	}{
		{"other", work, prompt, ErrNativeIncompatible},
		{"claude", "relative", prompt, ErrNativeIncompatible},
		{"claude", work, "", ErrNativeIncompatible},
		{"claude", work, "--dangerously-skip-permissions", ErrNativeIncompatible},
	} {
		if _, err := DispatchCommand(c.adapter, c.dir, c.prompt, ""); !errors.Is(err, c.want) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := DispatchCommand("codex", work, prompt, ""); !errors.Is(err, ErrNativeUnavailable) {
		t.Fatalf("missing executable: %v", err)
	}
}

func TestDispatchCommandNamesANewClaudeConversation(t *testing.T) {
	bin, work := t.TempDir(), t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	id := NewSessionID()
	if NativeSessionID(id) != id || id[14] != '4' || NewSessionID() == id {
		t.Fatalf("session ID %q", id)
	}
	cmd, err := DispatchCommand("claude", work, "Shipit task x", id)
	if err != nil || !reflect.DeepEqual(cmd.Args, []string{filepath.Join(bin, "claude"), "--session-id", id, "Shipit task x"}) {
		t.Fatalf("claude dispatch %q %v", cmd.Args, err)
	}
	for _, c := range []struct{ adapter, id string }{{"codex", id}, {"claude", "latest"}, {"claude", "0199A213-81C0-7800-8AA1-BBAB2A035A53"}} {
		if _, err := DispatchCommand(c.adapter, work, "prompt", c.id); !errors.Is(err, ErrNativeIncompatible) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
}

func TestResumeCommandReopensOneConversationInItsDirectory(t *testing.T) {
	bin, work := t.TempDir(), t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for adapter, want := range map[string][]string{"claude": {"--resume", testNativeID}, "codex": {"resume", testNativeID}} {
		cmd, err := ResumeCommand(adapter, work, testNativeID)
		if err != nil || !reflect.DeepEqual(cmd.Args, append([]string{filepath.Join(bin, adapter)}, want...)) || cmd.Dir != work || cmd.Env == nil {
			t.Fatalf("%s resume %q in %q: %v", adapter, cmd.Args, cmd.Dir, err)
		}
	}
	for _, c := range []struct{ adapter, dir, id string }{{"other", work, testNativeID}, {"claude", "relative", testNativeID},
		{"codex", work, ""}, {"codex", work, "--last"}} {
		if _, err := ResumeCommand(c.adapter, c.dir, c.id); !errors.Is(err, ErrNativeIncompatible) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := ResumeCommand("codex", work, testNativeID); !errors.Is(err, ErrNativeUnavailable) {
		t.Fatalf("missing executable: %v", err)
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

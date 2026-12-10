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
		cmd, err := DispatchCommand(adapter, work, prompt)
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
		if _, err := DispatchCommand(c.adapter, c.dir, c.prompt); !errors.Is(err, c.want) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := DispatchCommand("codex", work, prompt); !errors.Is(err, ErrNativeUnavailable) {
		t.Fatalf("missing executable: %v", err)
	}
}

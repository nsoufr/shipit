package project

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestOnboardingRejectsUnusableCheckoutOutput(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	for _, tc := range []struct {
		name, topLevel string
		want           error
	}{
		{"changed checkout", "exit 1", ErrGitDiscovery},
		{"relative checkout", "printf 'relative\\n'", ErrGitDiscovery},
		{"missing checkout", "printf '/unavailable-fixture\\n'", ErrPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf("#!/bin/sh\ncase \"$2\" in\n--is-inside-work-tree) printf 'true\\n%%s\\n' %q ;;\n*) %s ;;\nesac\n",
				root, tc.topLevel)
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := DiscoverWorktree(t.Context(), root); !errors.Is(err, tc.want) {
				t.Fatalf("checkout output: %v, want %v", err, tc.want)
			}
		})
	}
}

func TestOnboardingRejectsUnresolvableWritePaths(t *testing.T) {
	root := t.TempDir()
	dangling := filepath.Join(root, "missing-destination")
	if err := os.Symlink(filepath.Join(root, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dangling, filepath.Join(dangling, "subroot"), "shipit-unavailable-relative-fixture"} {
		if err := CheckWritePaths([]string{root}, path); !errors.Is(err, ErrRepositoryWritePath) {
			t.Fatalf("unresolved write destination %q: %v", path, err)
		}
	}
}

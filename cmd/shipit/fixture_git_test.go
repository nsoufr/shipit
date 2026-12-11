package main

import (
	"github.com/contribyard/shipit/internal/project"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func buildFixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = project.GitEnvironment(os.Environ())
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %v: %s", args, err, data)
	}
	return strings.TrimSpace(string(data))
}

func quoteBuildFixtureArg(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}

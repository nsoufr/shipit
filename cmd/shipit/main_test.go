package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCLI(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "shipit")
	buildArgs := []string{"build", "-buildvcs=false", "-o", binary}
	coverageDir := os.Getenv("SHIPIT_COVERAGE_DIR")
	if coverageDir != "" {
		buildArgs = append(buildArgs, "-cover", "-covermode=atomic", "-coverpkg=./...")
	}
	build := exec.CommandContext(t.Context(), "go", append(buildArgs, "./cmd/shipit")...)
	build.Dir = filepath.Join("..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Shipit: %v\n%s", err, output)
	}

	const usage = "Usage: shipit [help | version]\n"
	const argumentError = "shipit: expected help or version\n" + usage
	for _, tt := range []struct {
		name   string
		args   []string
		stdout string
		stderr string
		code   int
	}{
		{name: "no arguments", stdout: usage},
		{name: "help command", args: []string{"help"}, stdout: usage},
		{name: "help short option", args: []string{"-h"}, stdout: usage},
		{name: "help long option", args: []string{"--help"}, stdout: usage},
		{name: "version command", args: []string{"version"}, stdout: "shipit 0.1.0-dev\n"},
		{name: "version option", args: []string{"--version"}, stdout: "shipit 0.1.0-dev\n"},
		{name: "unknown command", args: []string{"unknown"}, stderr: argumentError, code: 2},
		{name: "extra arguments", args: []string{"version", "extra"}, stderr: argumentError, code: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			cmd := exec.CommandContext(t.Context(), binary, tt.args...)
			cmd.Stderr = &stderr
			if coverageDir != "" {
				cmd.Env = append(cmd.Environ(), "GOCOVERDIR="+coverageDir)
			}
			stdout, err := cmd.Output()
			var code int
			if err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("run Shipit: %v", err)
				}
				code = exitErr.ExitCode()
			}
			if code != tt.code || string(stdout) != tt.stdout || stderr.String() != tt.stderr {
				t.Errorf("exit/stdout/stderr = %d/%q/%q, want %d/%q/%q", code, stdout, stderr.String(), tt.code, tt.stdout, tt.stderr)
			}
		})
	}
}

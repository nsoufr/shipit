package main

import "testing"

func TestCLI(t *testing.T) {
	f := newCLIFixture(t)

	const usage = rootHelp
	const argumentError = "shipit: Invalid arguments. Run shipit help or use --help on the command.\n"
	for _, tt := range []struct {
		name   string
		args   []string
		stdout string
		stderr string
		code   int
	}{
		{name: "no arguments opens overview", stderr: "shipit: Open overview in a foreground terminal with terminal input and output.\n", code: 4},
		{name: "removed overview command", args: []string{"overview"}, stderr: argumentError, code: 2},
		{name: "help command", args: []string{"help"}, stdout: usage},
		{name: "help short option", args: []string{"-h"}, stdout: usage},
		{name: "help long option", args: []string{"--help"}, stdout: usage},
		{name: "version command", args: []string{"version"}, stdout: "shipit 0.1.0-dev\n"},
		{name: "version option", args: []string{"--version"}, stdout: "shipit 0.1.0-dev\n"},
		{name: "unknown command", args: []string{"unknown"}, stderr: argumentError, code: 2},
		{name: "extra arguments", args: []string{"version", "extra"}, stderr: argumentError, code: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := f.call(t, tt.args...)
			if got.code != tt.code || got.out != tt.stdout || got.errOut != tt.stderr {
				t.Errorf("exit/stdout/stderr = %d/%q/%q, want %d/%q/%q", got.code, got.out, got.errOut, tt.code, tt.stdout, tt.stderr)
			}
		})
	}
}

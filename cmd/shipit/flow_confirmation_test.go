package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func flowControlArgs(args []string) bool {
	for i, arg := range args {
		switch {
		case arg == "flow" && i+1 < len(args):
			switch args[i+1] {
			case "accept", "run", "autopilot", "trigger":
				return true
			case "script", "watchers":
				return i+2 < len(args) && args[i+2] == "restart" || i+2 < len(args) && args[i+2] == "run"
			}
			return false
		case arg == "project" && i+2 < len(args) && args[i+1] == "execution":
			return args[i+2] == "enable" || args[i+2] == "pause"
		}
	}
	return false
}

func controlTestTTY(t *testing.T, cmd *exec.Cmd, answer ...string) (*os.File, *os.File) {
	t.Helper()
	master, slave, err := pty.Open()
	sessionOK(t, err)
	_, err = term.MakeRaw(int(slave.Fd()))
	sessionOK(t, err)
	t.Cleanup(func() { _ = master.Close(); _ = slave.Close() })
	cmd.Stdin, cmd.Stdout = slave, slave
	line := "yes\n"
	if len(answer) != 0 {
		line = answer[0]
	}
	_, err = io.WriteString(master, line)
	sessionOK(t, err)
	return master, slave
}

func runConfirmedCommand(t *testing.T, cmd *exec.Cmd, answer ...string) cliResult {
	t.Helper()
	master, slave := controlTestTTY(t, cmd, answer...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	sessionOK(t, cmd.Start())
	sessionOK(t, slave.Close())
	out, _ := io.ReadAll(master)
	var code int
	if err := cmd.Wait(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	diagnostic := stderr.String()
	if _, rest, found := strings.Cut(diagnostic, "Type yes to confirm: "); found {
		diagnostic = rest
	}
	return cliResult{code, string(out), diagnostic}
}

func TestCorrectionConfirmedFlowControl(t *testing.T) {
	f := newCLIFixture(t)
	owner := strings.Repeat("a", 64)
	args := []string{"--json", "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "fixture"}
	got := runConfirmedCommand(t, f.command(t, args...), "no\n")
	jsonError(t, got, 4, "confirmation_declined")
	cmd := f.command(t, args...)
	cmd.Env = append(cmd.Env, "SHIPIT_FLOW_CREDENTIAL=revoked-fixture")
	jsonError(t, runConfirmedCommand(t, cmd), 4, "flow_credential_denied")
	for _, args := range [][]string{
		{"flow", "autopilot"},
		{"flow", "autopilot", "on", "--help"},
	} {
		if got := f.call(t, args...); got.code != 0 || !strings.Contains(got.out, "--phase NAME") {
			t.Fatalf("missing autopilot help: %+v", got)
		}
	}
	jsonError(t, f.call(t, "--json", "flow", "autopilot", "toggle"), 2, "invalid_arguments")
	jsonError(t, f.call(t, "--json", "flow", "autopilot", "on", "--phase", "bad/name", "--project-id", owner), 2, "invalid_arguments")
	auto := []string{"--json", "flow", "autopilot", "on", "--phase", "intake", "--project-id", owner}
	accept := []string{"--json", "flow", "accept", "--project-id", owner, "--digest", strings.Repeat("a", 64)}
	release := []string{"--json", "flow", "release-claim", "--project-id", owner, "--run-id", "run_" + strings.Repeat("b", 32),
		"--actor", "fixture", "--note", "Released"}
	jsonError(t, f.call(t, auto...), 3, "unavailable")
	jsonError(t, f.call(t, accept...), 3, "unavailable")
	for _, action := range [][]string{auto, release} {
		jsonError(t, f.call(t, append([]string{"--runtime-dir", "relative"}, action...)...), 1, "unsafe_path")
		badScope := append([]string(nil), action...)
		for i, arg := range badScope {
			if arg == "--project-id" {
				badScope[i], badScope[i+1] = "--repo", f.root
				break
			}
		}
		if got := f.call(t, badScope...); got.code == 0 {
			t.Fatalf("invalid worktree scope: %+v", got)
		}
	}
	sessionOK(t, os.Mkdir(f.config, 0700))
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "Synthetic skill")
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}}],"done":"intake"}},"projects":{"`+owner+`":{"flow":"fixture"}}}`)
	f.startDaemon(t, "daemon")
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Fixture")
	jsonError(t, f.call(t, "--json", "flow", "autopilot", "on", "--phase", "missing", "--project-id", owner), 4, "invalid_input")
	if got := f.call(t, auto[1:]...); got.code != 0 || !strings.Contains(got.out, "Autopilot is on") {
		t.Fatalf("initial creation default not applied: %+v", got)
	}
	off := append([]string(nil), auto[1:]...)
	off[2] = "off"
	if got := f.call(t, off...); got.code != 0 || !strings.Contains(got.out, "Autopilot is off") {
		t.Fatalf("CLI did not turn autopilot off: %+v", got)
	}
}

func TestCorrectionConfirmationCanBeInterrupted(t *testing.T) {
	f := newCLIFixture(t)
	cmd := f.command(t, "--json", "project", "execution", "enable", "--project-id", strings.Repeat("a", 64), "--actor", "fixture", "--revision", "0")
	controlTestTTY(t, cmd, "")
	stderr, err := cmd.StderrPipe()
	sessionOK(t, err)
	sessionOK(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	prompt := make(chan string, 1)
	done := make(chan string, 1)
	go func() {
		r := bufio.NewReader(stderr)
		line, _ := r.ReadString('\n')
		prompt <- line
		line, _ = r.ReadString('\n')
		done <- line
	}()
	select {
	case line := <-prompt:
		if !strings.Contains(line, "execution: enable") {
			t.Fatal(line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("operator confirmation did not appear")
	}
	sessionOK(t, cmd.Process.Signal(syscall.SIGINT))
	select {
	case line := <-done:
		var exit *exec.ExitError
		if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 130 || !strings.Contains(line, "canceled") {
			t.Fatalf("interrupting confirmation: %v, %q", err, line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("operator confirmation ignored interrupt")
	}
}

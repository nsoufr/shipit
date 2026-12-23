package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/creack/pty"
)

func TestProjectSessionStartWithRedirectedStdin(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	f.checkout = repo
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	successJSON[initResult](t, f, append([]string{"init", "--no-service"}, prepareOnboardingSkills(t, f)...)...)
	harness := strings.Replace(conversationHarness, "read line", "[ -t 0 ] || exit 5", 1)
	bin := dispatchPath(t, f, "project-controlling-tty", map[string]string{"claude": harness})

	launch := func(rows, cols uint16) cliResult {
		t.Helper()
		cmd := f.command(t, "--json", "session", "start", "--prompt", "Inspect under redirected input.")
		cmd.Env = append(cmd.Env, "PATH="+bin, "TERM=xterm-256color")
		// The session leader has a controlling tty on fd 3, while
		// os/exec supplies /dev/null for its unset standard input.
		master, slave, err := pty.Open()
		sessionOK(t, err)
		defer func() { _ = master.Close(); _ = slave.Close() }()
		sessionOK(t, pty.Setsize(slave, &pty.Winsize{Rows: rows, Cols: cols}))
		cmd.ExtraFiles = []*os.File{slave}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 3}
		return runCommand(t, cmd)
	}
	jsonError(t, launch(0, 0), 4, "dispatch_terminal")
	assertOnboardingAbsent(t, filepath.Join(bin, "claude.log"))
	receipt, stderr := projectSessionResult(t, launch(24, 80))
	if receipt.ProjectID != owner.ID || receipt.Status != "exited" || receipt.Harness != "claude" ||
		!strings.Contains(stderr, "Harness Claude · profile harness default") {
		t.Fatalf("controlling-terminal dispatch: %+v, %q", receipt, stderr)
	}
}

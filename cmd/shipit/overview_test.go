package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestOverviewCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	scope := []string{"--project-id", string(owner.ID)}
	successJSON[tracking.Project](t, f, append([]string{"project", "create", "--name", "Overview Fixture"}, scope...)...)
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "A fixture card"}, scope...)...)

	cmd := f.command(t, "overview")
	cmd.Dir = repo
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	expect("A fixture card")
	expect("Overview Fixture")
	// The daemon supplies whole-project phase counts for the tabs. The
	// renderer redraws only changed cells, so the Backlog count is checked
	// after it changes style below.
	expect("Shaping 0")
	expect("Delivered")
	expect("0·0·0")
	send("m")
	expect("parent")
	send("?")
	expect("Keys · Board")
	expect("Expand or collapse metrics")
	send("?")
	expect("A fixture card")
	// The only status section has no neighbour, so Right keeps the card
	// selected and Enter still opens it.
	send("\x1b[C\r")
	expect("Comments")
	send("\x1b")
	// The detail breadcrumb also names the task, so wait for the expanded
	// metrics row that only the board draws before sending the next key.
	expect(" impl · ")
	send("\t")
	expect("Shaping 0")
	send("\x1b[Z")
	// Counts are hidden while the phase loads, so wait for the rewritten later
	// tabs and the Backlog card instead of a "Backlog 1" written in one piece.
	expect("Shaping 0")
	expect("A fixture card")
	resize(4, 18)
	expect("Terminal too small")
	resize(22, 120)
	expect("A fixture card")
	send("q")
	wait(0)
	after := successJSON[tracking.Task](t, f, append([]string{"task", "get", "--task-id", string(task.ID)}, scope...)...)
	if !reflect.DeepEqual(task, after) {
		t.Fatalf("overview changed task: before %+v after %+v", task, after)
	}
}

func runOverviewTTY(t *testing.T, cmd *exec.Cmd) (expect, send func(string), resize func(uint16, uint16), wait func(int)) {
	t.Helper()
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	master, slave, err := pty.Open()
	sessionOK(t, err)
	t.Cleanup(func() { _ = master.Close(); _ = slave.Close() })
	sessionOK(t, pty.Setsize(master, &pty.Winsize{Rows: 22, Cols: 120}))
	initial, err := term.GetState(int(slave.Fd()))
	sessionOK(t, err)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	sessionOK(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	output := make(chan []byte, 32)
	go func() {
		defer close(output)
		buffer := make([]byte, 4096)
		for {
			n, err := master.Read(buffer)
			if err != nil {
				return
			}
			select {
			case output <- bytes.Clone(buffer[:n]):
			case <-t.Context().Done():
				return
			}
		}
	}()
	var received strings.Builder
	expect = func(fragment string) {
		t.Helper()
		deadline := time.NewTimer(8 * time.Second)
		defer deadline.Stop()
		for !strings.Contains(received.String(), fragment) {
			select {
			case data := <-output:
				received.Write(data)
			case <-done:
				t.Fatalf("overview exited before %q: %q", fragment, received.String())
			case <-deadline.C:
				t.Fatalf("overview did not render %q: %q", fragment, received.String())
			}
		}
	}
	send = func(keys string) {
		t.Helper()
		received.Reset()
		_, err := io.WriteString(master, keys)
		sessionOK(t, err)
	}
	wait = func(code int) {
		t.Helper()
		select {
		case err := <-done:
			if code == 0 {
				sessionOK(t, err)
			} else {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != code {
					t.Fatalf("overview exit %v, want %d", err, code)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatal("overview did not quit")
		}
		restored, err := term.GetState(int(slave.Fd()))
		sessionOK(t, err)
		if !reflect.DeepEqual(initial, restored) {
			t.Fatal("overview left terminal modes changed")
		}
	}
	resize = func(rows, columns uint16) {
		received.Reset()
		sessionOK(t, pty.Setsize(master, &pty.Winsize{Rows: rows, Cols: columns}))
	}
	return expect, send, resize, wait
}

func TestOverviewCLIRecoveryAndInterrupt(t *testing.T) {
	f := newCLIFixture(t)
	cmd := f.command(t, "overview")
	expect, send, _, wait := runOverviewTTY(t, cmd)
	expect("daemon disconnected")
	stop := f.startDaemon(t, "daemon")
	send("r")
	expect("No registered projects")
	scope := []string{"--project-id", strings.Repeat("b", 64)}
	successJSON[tracking.Project](t, f, append([]string{"project", "create", "--name", "Chosen fixture"}, scope...)...)
	send("r")
	expect("Chosen fixture")
	send("\x1b[B\r")
	// The renderer redraws only changed cells. When the first board frame is
	// drawn before the phase counts arrive, "Backlog 0" is never written as one
	// piece, but adding the counts shifts and rewrites every later tab.
	expect("Shaping 0")
	expect("no cards on this page")
	expect("live · as of")
	stop(syscall.SIGTERM)
	send("r")
	expect("daemon disconnected")
	expect("stale since")
	stop = f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "After reconnect"}, scope...)...)
	send("r")
	expect(task.Title)
	sessionOK(t, cmd.Process.Signal(os.Interrupt))
	wait(130)
}

func TestOverviewCLIArguments(t *testing.T) {
	f := newCLIFixture(t)
	if got := f.call(t, "overview", "--help"); got.code != 0 || !strings.Contains(got.out, "shipit [global options] overview") {
		t.Fatalf("overview help: %+v", got)
	}
	jsonError(t, f.call(t, "--json", "overview"), 2, "invalid_arguments")
	for _, args := range [][]string{
		{"--repo", ""}, {"--project-id", ""}, {"--repo", "/tmp", "--project-id", "id"}, {"extra"}, {"--unknown"},
	} {
		if got := f.call(t, append([]string{"overview"}, args...)...); got.code != 2 || got.out != "" {
			t.Fatalf("overview accepted bad arguments %v: %+v", args, got)
		}
	}
	if got := f.call(t, "--runtime-dir", "relative", "overview"); got.code != 1 || got.out != "" {
		t.Fatalf("overview accepted relative runtime: %+v", got)
	}
	if got := f.call(t, "overview", "--project-id", "bad"); got.code != 4 || got.out != "" {
		t.Fatalf("overview accepted invalid project ID: %+v", got)
	}
	if got := f.call(t, "overview", "--repo", f.root); got.code == 0 || got.out != "" {
		t.Fatalf("overview accepted explicit non-repository: %+v", got)
	}
	master, slave, err := pty.Open()
	sessionOK(t, err)
	defer master.Close()
	defer slave.Close()
	withTerminalOutput := f.command(t, "overview")
	withTerminalOutput.Stdout = slave
	var stderr bytes.Buffer
	withTerminalOutput.Stderr = &stderr
	err = withTerminalOutput.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 || !strings.Contains(stderr.String(), "foreground terminal") {
		t.Fatalf("overview accepted terminal output alone: %v, %q", err, stderr.String())
	}
	if got := f.call(t, "overview"); got.code != 4 || !strings.Contains(got.errOut, "terminal") || got.out != "" {
		t.Fatalf("overview without a terminal: %+v", got)
	}
}

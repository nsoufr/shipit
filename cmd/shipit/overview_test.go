package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strconv"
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

	cmd := f.command(t)
	cmd.Dir = repo
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	// Below 30 rows the tabs are one row, so each label is written as one
	// piece; the outlined tabs are checked at 30 rows below.
	resize(29, 120)
	expect("A fixture card")
	expect("Overview Fixture")
	// The daemon supplies whole-project phase counts for the tabs. The
	// renderer redraws only changed cells, so check Shaping's complete label.
	expect("Shaping 0")
	expect("7d Phase exits")
	expect("Queued ")
	send("m")
	// The open metrics draw no lead time without a measured one; the
	// quota row is one dim run of text.
	expect("Quota not reported yet")
	send("?")
	expect("Keys · Board")
	// The grouped overlay is taller than 29 rows: Navigate shows first and
	// Page Down scrolls to the View group.
	expect("Navigate")
	send("\x1b[6~")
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
	expect("Quota not reported yet")
	// The board opens on the Overview tab. Wait for the Backlog metrics
	// after switching, since tab counts can already be visible while loading.
	send("\t")
	expect("backlog · ")
	expect("Backlog 1")
	send("\x1b[Z")
	// Back on the Overview, Shift+F searches every phase. While the input has
	// focus, q is query text rather than quit. The search applies once the
	// tab loads, so the match count names the Overview scope.
	send("Ffixture")
	expect("1 of 1 in Overview")
	send(strings.Repeat("\x7f", len("fixture")) + "qz\r")
	expect("no cards match")
	// Esc clears the search and stays on the board. The card replaces the
	// empty-result row, so it is drawn anew; wait for it before the next key,
	// which would otherwise be read together with Esc as Alt+key.
	send("\x1b")
	expect("A fixture card")
	resize(4, 18)
	expect("Terminal too small")
	resize(30, 120)
	expect("Quota not reported yet")
	expect("A fixture card")
	// From 30 rows the tabs are outlined and the phases joined by ›.
	expect("│›│")
	send("q")
	wait(0)

	// A terminal that declares truecolor gets the theme: the purple top
	// edge of the selected tab and the selection band's fill.
	cmd = f.command(t)
	cmd.Dir = repo
	cmd.Env = append(cmd.Env, "COLORTERM=truecolor")
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect("A fixture card")
	expect("144;80;233")
	expect("42;26;82")
	send("q")
	wait(0)
	after := successJSON[tracking.Task](t, f, append([]string{"task", "get", "--task-id", string(task.ID)}, scope...)...)
	if !reflect.DeepEqual(task, after) {
		t.Fatalf("overview changed task: before %+v after %+v", task, after)
	}
}

func runOverviewTTY(t *testing.T, cmd *exec.Cmd) (expect, send func(string), resize func(uint16, uint16), wait func(int)) {
	t.Helper()
	expectInOrder, send, resize, wait := runOverviewTTYOrdered(t, cmd)
	return func(fragment string) {
		t.Helper()
		expectInOrder(fragment)
	}, send, resize, wait
}

func runOverviewTTYOrdered(t *testing.T, cmd *exec.Cmd) (expect func(...string), send func(string), resize func(uint16, uint16), wait func(int)) {
	t.Helper()
	// The ANSI-16 palette unless the caller's environment chooses another.
	cmd.Env = append([]string{"COLORTERM=", "NO_COLOR="}, append(cmd.Env, "TERM=xterm-256color")...)
	master, slave, err := pty.Open()
	sessionOK(t, err)
	t.Cleanup(func() { _ = master.Close(); _ = slave.Close() })
	// Tall enough for the task details and its pinned footer.
	sessionOK(t, pty.Setsize(master, &pty.Winsize{Rows: 30, Cols: 120}))
	// macOS revokes the slave when the session it controls ends.
	initial, err := term.GetState(int(master.Fd()))
	sessionOK(t, err)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	sessionOK(t, cmd.Start())
	done, exited := make(chan error, 1), make(chan struct{})
	go func() { done <- cmd.Wait(); close(done); close(exited) }()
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
	expect = func(fragments ...string) {
		t.Helper()
		deadline := time.NewTimer(8 * time.Second)
		defer deadline.Stop()
		// Keep the transcript for independent calls. Within one assertion,
		// each marker must follow the preceding one in the terminal stream.
		offset := 0
		unread, running := (<-chan []byte)(output), (<-chan struct{})(exited)
		for _, fragment := range fragments {
			for {
				if index := strings.Index(received.String()[offset:], fragment); index >= 0 {
					offset += index + len(fragment)
					break
				}
				select {
				case data, open := <-unread:
					if !open {
						unread = nil
					}
					received.Write(data)
				case <-running:
					// A command can end before its last output was read here.
					running = nil
					deadline.Reset(time.Second)
				case <-deadline.C:
					if running == nil {
						t.Fatalf("overview exited before %q: %q", fragment, received.String())
					}
					t.Fatalf("overview did not render %q: %q", fragment, received.String())
				}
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
		restored, err := term.GetState(int(master.Fd()))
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
	cmd := f.command(t)
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	// One-row tabs write each label as one piece.
	resize(29, 120)
	// No daemon runs: bare shipit starts one from this terminal.
	killFixtureDaemon(t, f)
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
	// The daemon goes away while the overview is open. The overview reports
	// it and does not start another: only starting shipit does.
	if got := f.call(t, "daemon", "kill"); got.code != 0 || !strings.HasPrefix(got.out, "Stopped the Shipit daemon (PID ") {
		t.Fatalf("kill the started daemon: %+v", got)
	}
	send("r")
	expect("daemon disconnected")
	expect("stale since")
	noFixtureDaemon(t, f)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "After reconnect"}, scope...)...)
	send("r")
	expect(task.Title)
	sessionOK(t, cmd.Process.Signal(os.Interrupt))
	wait(130)
}

func TestOverviewCLIArguments(t *testing.T) {
	f := newCLIFixture(t)
	jsonError(t, f.call(t, "--json"), 2, "invalid_arguments")
	for _, args := range [][]string{
		{"overview"}, {"overview", "--help"}, {"overview", "--project-id", strings.Repeat("a", 64)},
		{"--project-id", strings.Repeat("a", 64)}, {"--repo", f.root}, {"--unknown"},
	} {
		if got := f.call(t, args...); got.code != 2 || got.out != "" {
			t.Fatalf("bare overview accepted removed arguments %v: %+v", args, got)
		}
	}
	if got := f.call(t, "--runtime-dir", "relative"); got.code != 1 || got.out != "" {
		t.Fatalf("overview accepted relative runtime: %+v", got)
	}
	master, slave, err := pty.Open()
	sessionOK(t, err)
	defer master.Close()
	defer slave.Close()
	withTerminalOutput := f.command(t)
	withTerminalOutput.Stdout = slave
	var stderr bytes.Buffer
	withTerminalOutput.Stderr = &stderr
	err = withTerminalOutput.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 || !strings.Contains(stderr.String(), "foreground terminal") {
		t.Fatalf("overview accepted terminal output alone: %v, %q", err, stderr.String())
	}
	if got := f.call(t); got.code != 4 || !strings.Contains(got.errOut, "terminal") || got.out != "" {
		t.Fatalf("overview without a terminal: %+v", got)
	}
}

// Another CLI process changes a task while the overview shows it. The open
// task view is never polled, so only the daemon's change wait can show the
// change, and it does so before the 5-second board refresh.
func TestOverviewCLIPushUpdates(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	scope := []string{"--project-id", string(owner.ID)}
	successJSON[tracking.Project](t, f, append([]string{"project", "create", "--name", "Push Fixture"}, scope...)...)
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Card before"}, scope...)...)

	cmd := f.command(t)
	cmd.Dir = repo
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	resize(30, 120)
	expect("Card before")
	expect("live · as of")
	// A new card appears on the board without waiting for the refresh.
	start := time.Now()
	successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Card pushed"}, scope...)...)
	expect("Card pushed")
	if elapsed := time.Since(start); elapsed >= 4*time.Second {
		t.Fatalf("board change took %s", elapsed)
	}
	// Open the first card's task view; its title changes in place.
	send("\r")
	expect("Comments")
	successJSON[tracking.Task](t, f, append([]string{"task", "update", "--task-id", string(task.ID), "--revision",
		strconv.FormatUint(task.Revision, 10), "--title", "Title pushed"}, scope...)...)
	expect("Title pushed")
	send("\x1b")
	expect("Card pushed")
	send("q")
	wait(0)
}

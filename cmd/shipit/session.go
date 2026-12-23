package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const sessionHelp = "Usage: shipit [global options] session <start|open|status>\n"

func sessionCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText(sessionHelp), nil
	}
	action := args[0]
	if action == "start" {
		return sessionStartCommand(ctx, global, args[1:])
	}
	var scope trackingOptions
	var runID string
	f := newFlags()
	f.text("project-id", &scope.projectID)
	f.text("repo", &scope.repo)
	usage := scopeHelp
	switch action {
	case "open":
		f.text("run-id", &runID)
		usage += " [--run-id ID]"
	case "status":
	default:
		return nil, argumentError
	}
	err := f.Parse(args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return helpText("Usage: shipit [global options] session " + action + " " + usage + " <task>\n"), nil
	}
	task, run := tracking.TaskID(f.Arg(0)), tracking.RunID(runID)
	if err != nil || f.NArg() != 1 || !task.Valid() || !scope.validScopeOptions(f) ||
		f.seen["run-id"] && !run.Valid() {
		return nil, argumentError
	}
	_, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := scope.project(ctx)
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: settings.RuntimeDir}
	if action == "status" {
		return client.NativeStatus(ctx, owner, task)
	}

	return runNativeTerminal(ctx, client, owner, task, run, nil)
}

func runNativeTerminal(ctx context.Context, client daemon.Client, owner project.ID, task tracking.TaskID,
	run tracking.RunID, review *tracking.NativeOpenReview) (any, error) {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTSTP)
	defer stop()
	terminal := os.Getenv("TERM")
	if !harness.ValidTerminal(terminal) {
		return nil, daemon.ErrNativeTerminal
	}
	fd, err := unix.Open("/dev/tty", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, daemon.ErrNativeTerminal
	}
	tty := os.NewFile(uintptr(fd), "/dev/tty")
	var inputDone <-chan struct{}
	defer func() {
		_ = tty.Close()
		if inputDone != nil {
			// The provider master is already closed by the client. Wait for
			// the input bridge to leave before giving stdin back to the TUI.
			<-inputDone
		}
	}()
	size, err := foregroundSize(fd)
	if err != nil {
		return nil, err
	}
	got, err := client.OpenReviewedNativeSession(ctx, owner, task, run, terminal, size.Row, size.Col, func(master *os.File, done <-chan struct{}) error {
		var attachErr error
		inputDone, attachErr = attachNativeTerminal(ctx, tty, fd, master, done)
		return attachErr
	}, review)
	if err != nil {
		return nil, err
	}
	switch {
	case got.State == tracking.NativeStartFailed:
		return nil, problem{"native_start_failed", "The provider could not start. Check its executable and session status.", 1}
	case got.State == tracking.NativeUncertain:
		return nil, problem{"native_ownership_uncertain", "The provider stopped responding without confirmed process termination. Inspect session status. Shipit is preserving the worktree.", 7}
	case *got.ExitCode != 0:
		return nil, problem{"native_exit_failed", fmt.Sprintf("The native provider exited with status %d. See its terminal output and session status.", *got.ExitCode), 1}
	default:
		return got, nil
	}
}

func foregroundSize(fd int) (*unix.Winsize, error) {
	group, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || group != unix.Getpgrp() {
		return nil, daemon.ErrNativeTerminal
	}
	size, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil || size.Row == 0 || size.Col == 0 {
		return nil, daemon.ErrNativeTerminal
	}
	return size, nil
}

func attachNativeTerminal(ctx context.Context, tty *os.File, fd int, master *os.File, done <-chan struct{}) (inputDone <-chan struct{}, err error) {
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, term.Restore(fd, state)) }()
	changes := make(chan os.Signal, 1)
	signal.Notify(changes, syscall.SIGWINCH)
	defer signal.Stop(changes)

	if err := resizeNativeTerminal(fd, master); err != nil {
		return nil, err
	}

	input := make(chan struct{})
	go func() {
		defer close(input)
		_, _ = io.Copy(master, tty)
	}()
	output := make(chan error, 1)
	go func() {
		_, err := io.Copy(tty, master)
		// Linux PTY masters end with EIO once the last slave closes.
		var terminalErr *os.PathError
		if errors.Is(err, unix.EIO) && errors.As(err, &terminalErr) && terminalErr.Op == "read" {
			err = nil
		}
		output <- err
	}()
	for {
		select {
		case <-ctx.Done():
			return input, ctx.Err()
		case err := <-output:
			if err != nil {
				return input, err
			}
			output = nil
		case <-changes:
			// A resize can race the provider's exit. The final reply
			// still determines whether the daemon has termination proof.
			_ = resizeNativeTerminal(fd, master)
		case <-done:
			if output == nil {
				return input, nil
			}
			timer := time.NewTimer(250 * time.Millisecond)
			defer timer.Stop()
			select {
			case err := <-output:
				return input, err
			case <-timer.C:
				return input, nil
			case <-ctx.Done():
				return input, ctx.Err()
			}
		}
	}
}

func resizeNativeTerminal(fd int, master *os.File) error {
	size, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil {
		return err
	}
	raw, err := master.SyscallConn()
	if err != nil {
		return err
	}
	var resizeErr error
	err = raw.Control(func(fd uintptr) {
		resizeErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, size)
	})
	return errors.Join(err, resizeErr)
}

func formatNativeStatus(status tracking.NativeStatus) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Native session for task %s\n", status.TaskID)
	if status.Last != nil {
		fmt.Fprint(&text, formatNativeSession(*status.Last))
		if status.Last.Held() {
			text.WriteString("Ownership is held. Without a durable stop result, Shipit preserves the workspace and blocks another open.\n")
		}
	}
	if len(status.Candidates) == 0 {
		text.WriteString("No verified continuation with a ready workspace.\n")
	} else {
		text.WriteString("Selectable runs\n")
		for _, id := range status.Candidates {
			text.WriteString(formatNativeRun(id, status.CandidateDetails[id]))
		}
		if status.MoreCandidates {
			text.WriteString("Additional verified runs exist. An exact run ID can be supplied with --run-id.\n")
		}
	}
	if len(status.Released) > 0 {
		text.WriteString("Released runs (workspace released; not resumable)\n")
		for _, id := range status.Released {
			text.WriteString(formatNativeRun(id, status.CandidateDetails[id]))
		}
	}
	if status.MoreReleased {
		text.WriteString("Additional released runs are recorded.\n")
	}
	if len(status.History) > 0 {
		text.WriteString("Other daemon runs\n")
		for _, id := range status.History {
			text.WriteString(formatNativeRun(id, status.CandidateDetails[id]))
		}
	}
	if status.MoreHistory {
		text.WriteString("Additional daemon runs are recorded.\n")
	}
	return text.String()
}

// formatNativeRun names a listed run with its optional outcome members:
// its run number in its retry series, outcome, manual marker and reason.
func formatNativeRun(id tracking.RunID, details tracking.NativeCandidateDetails) string {
	line := "  " + string(id)
	if details.Attempt > 0 {
		line += fmt.Sprintf(" · run %d/%d", details.Attempt, details.Limit)
	}
	if details.Outcome != "" {
		line += " · " + strings.ReplaceAll(string(details.Outcome), "_", " ")
	}
	if details.Manual {
		line += " · manual"
	}
	if details.State != "" {
		line += " · " + details.Adapter + " · " + details.State.Label()
	}
	line += "\n"
	if details.Reason != "" {
		line += "    " + details.Reason + "\n"
	}
	return line
}

func formatNativeSession(session tracking.NativeSession) string {
	state := string(session.State)
	if session.ExitCode != nil {
		state = fmt.Sprintf("%s (%d)", state, *session.ExitCode)
	}
	return fmt.Sprintf("%s session %s for run %s, %s\n", session.Adapter, session.SessionID, session.RunID, state)
}

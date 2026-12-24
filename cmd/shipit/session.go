package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/muesli/cancelreader"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const sessionHelp = "Usage: shipit [global options] session <open|status>\n"

func sessionCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText(sessionHelp), nil
	}
	action := args[0]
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
	tty, keys, size, err := openNativeTerminal("/dev/tty")
	if err != nil {
		return nil, err
	}
	defer tty.Close()
	defer keys.Close()
	got, err := client.OpenReviewedNativeSession(ctx, owner, task, run, terminal, size.Row, size.Col, func(master *os.File, done <-chan struct{}) error {
		return attachNativeTerminal(ctx, tty, keys, master, done)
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

// openNativeTerminal opens the controlling terminal while this process is its
// foreground job, with a reader of its keys that can be stopped without
// taking one. The descriptor blocks: macOS cannot poll /dev/tty with kqueue,
// so Go would treat a nonblocking one as a file whose reads and writes fail
// with EAGAIN. The reader waits with select there and with epoll on Linux.
func openNativeTerminal(path string) (*os.File, cancelreader.CancelReader, *unix.Winsize, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, nil, daemon.ErrNativeTerminal
	}
	tty := os.NewFile(uintptr(fd), path)
	keys, err := terminalKeys(tty, runtime.GOOS == "darwin")
	if err != nil {
		_ = tty.Close()
		return nil, nil, nil, err
	}
	size, err := foregroundSize(fd)
	if err != nil {
		_, _ = keys.Close(), tty.Close()
		return nil, nil, nil, err
	}
	return tty, keys, size, nil
}

// terminalKeys reads the keys of tty until it is canceled. Where it waits
// with select, tty and the reader's own pipe, which takes the next two
// descriptors, must be below FD_SETSIZE: above it the reader cannot stop
// waiting for a key, or reads none.
func terminalKeys(tty *os.File, selects bool) (cancelreader.CancelReader, error) {
	if selects && tty.Fd() >= unix.FD_SETSIZE-2 {
		return nil, problem{"native_terminal", "Shipit was started with too many open files to read keys for the session. Open it from a new terminal.", 4}
	}
	keys, err := cancelreader.NewReader(tty)
	if err != nil {
		return nil, daemon.ErrNativeTerminal
	}
	return keys, nil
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

// drainLimit is how long the end of a session waits for the provider's last
// text, and for a terminal that takes none of it.
const drainLimit = 250 * time.Millisecond

// terminalOutput writes to a nonblocking terminal and waits while it is full.
// It gives up when ctx ends or, once the session is done, when the terminal
// takes nothing for drainLimit.
type terminalOutput struct {
	tty  *os.File
	ctx  context.Context
	done <-chan struct{}
}

func (o terminalOutput) Write(p []byte) (n int, err error) {
	const least, most = 100 * time.Microsecond, 20 * time.Millisecond
	done, wait := o.done, least
	var limit <-chan time.Time
	for {
		taken, err := o.tty.Write(p[n:])
		n += taken
		if !errors.Is(err, unix.EAGAIN) {
			return n, err
		}
		if taken > 0 {
			wait = least
			if limit != nil {
				limit = time.After(drainLimit)
			}
		}
		select {
		case <-o.ctx.Done():
			return n, o.ctx.Err()
		case <-limit:
			return n, os.ErrDeadlineExceeded
		case <-done:
			done, limit = nil, time.After(drainLimit)
		case <-time.After(wait):
			// macOS cannot poll /dev/tty, so this waits by the clock.
			wait = min(2*wait, most)
		}
	}
}

// attachNativeTerminal bridges the terminal and the provider's terminal until
// the daemon reports the end of the session. It returns once nothing reads or
// writes the terminal any more, so the next key belongs to its next reader
// and no late text covers the next screen.
func attachNativeTerminal(ctx context.Context, tty *os.File, keys cancelreader.CancelReader, master *os.File, done <-chan struct{}) (err error) {
	fd := int(tty.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unix.SetNonblock(fd, false), term.Restore(fd, state)) }()
	changes := make(chan os.Signal, 1)
	signal.Notify(changes, syscall.SIGWINCH)
	defer signal.Stop(changes)

	// A write must not hold the bridge. Keys are read once they are there.
	if err := errors.Join(unix.SetNonblock(fd, true), resizeNativeTerminal(fd, master)); err != nil {
		return err
	}

	ctx, stop := context.WithCancel(ctx)
	var bridge sync.WaitGroup
	defer func() {
		stop()
		keys.Cancel()
		// A provider that reads nothing can hold a write, and one that
		// prints nothing a read.
		_ = master.SetDeadline(time.Now())
		bridge.Wait()
	}()
	bridge.Go(func() { _, _ = io.Copy(master, keys) })
	output := make(chan error, 1)
	bridge.Go(func() {
		_, err := io.Copy(terminalOutput{tty, ctx, done}, master)
		// Linux PTY masters end with EIO once the last slave closes, and
		// macOS ones with EOF. A limit passes only after the session is done.
		var terminalErr *os.PathError
		if errors.Is(err, os.ErrDeadlineExceeded) ||
			errors.Is(err, unix.EIO) && errors.As(err, &terminalErr) && terminalErr.Op == "read" {
			err = nil
		}
		output <- err
	})
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-output:
			if err != nil {
				return err
			}
			// The provider's terminal is closed: no key can reach it.
			keys.Cancel()
			output = nil
		case <-changes:
			// A resize can race the provider's exit. The final reply
			// still determines whether the daemon has termination proof.
			_ = resizeNativeTerminal(fd, master)
		case <-done:
			keys.Cancel()
			if output == nil {
				return nil
			}
			// A process the provider left behind can keep its terminal open.
			_ = master.SetReadDeadline(time.Now().Add(drainLimit))
			select {
			case err := <-output:
				return err
			case <-ctx.Done():
				return ctx.Err()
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

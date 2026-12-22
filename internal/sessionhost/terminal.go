package sessionhost

import (
	"context"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// command is a process with an exact argument vector, environment and
// working directory.
func command(ctx context.Context, argv, env []string, dir string) *exec.Cmd {
	// #nosec G204 -- Hosts run an absolute executable from a validated spec, or a discovered absolute tmux with fixed subcommands, as separate arguments without a shell.
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = append([]string{}, env...), dir
	return cmd
}

// runInTerminal runs cmd in term and waits for it to exit.
//
// When this process is the foreground job of term, cmd gets its own
// foreground process group, so Ctrl-C and Ctrl-Z reach it and not Shipit,
// and Shipit takes the terminal back afterwards. Another terminal becomes
// the controlling terminal of a new session for cmd. Otherwise cmd runs in
// its own process group.
func runInTerminal(cmd *exec.Cmd, t Terminal) error {
	return runInTerminalWithStart(cmd, t, func() {}, func() error { return wait(cmd.Process.Pid) })
}

func runInTerminalWithStart(cmd *exec.Cmd, t Terminal, started func(), finish func() error) error {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = t.In, t.Out, t.Err
	fd := int(t.In.Fd())
	switch group, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); {
	case err == nil && group == unix.Getpgrp():
		cmd.SysProcAttr = &syscall.SysProcAttr{Foreground: true, Ctty: fd}
		signal.Ignore(syscall.SIGTTOU)
		defer signal.Reset(syscall.SIGTTOU)
		// A background process group takes the terminal back without SIGTTOU.
		defer func() { _ = unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, unix.Getpgrp()) }()
	case term.IsTerminal(fd):
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	default:
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Process.Release() }()
	started()
	return finish()
}

// stopped reports a stop by any signal. Darwin's WaitStatus.Stopped
// excludes SIGSTOP.
func stopped(status syscall.WaitStatus) bool { return uint32(status)&0xff == 0x7f }

// wait reaps pid and reports how it ended. Shipit is not a job-control
// shell: a process stopped with Ctrl-Z would leave it and Shipit waiting
// on each other with no way to resume it, so a stopped process group is
// continued at once. Go installs its signal handlers with SA_RESTART, so
// wait4 is not interrupted.
func wait(pid int) error {
	for {
		var status syscall.WaitStatus
		if _, err := syscall.Wait4(pid, &status, syscall.WUNTRACED, nil); err != nil {
			return err
		}
		switch {
		case stopped(status):
			_ = syscall.Kill(-pid, syscall.SIGCONT)
		case status.Signaled():
			return &ExitError{Code: -1, Signal: status.Signal()}
		case status.ExitStatus() != 0:
			return &ExitError{Code: status.ExitStatus()}
		default:
			return nil
		}
	}
}

package sessionhost

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const (
	ManagedStarted = "started"
	ManagedStop    = "stop"
	ManagedExit    = "exit"
)

func runManagedTerminal(cmd *exec.Cmd, terminal Terminal, path string) error {
	dir, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	pid, code := 0, -2
	err = runInTerminalWithStart(cmd, terminal, func() {
		pid = cmd.Process.Pid
		_ = dir.WriteFile(ManagedStarted, nil, 0600)
	}, func() error {
		var err error
		code, err = waitManagedProcess(pid, dir, syscall.Wait4)
		return err
	})
	if pid != 0 {
		deadline := time.Now().Add(2 * time.Second)
		for !errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			if time.Now().After(deadline) {
				return err
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if writeErr := dir.WriteFile("finished", []byte(strconv.Itoa(code)), 0600); writeErr == nil {
		_ = dir.Rename("finished", ManagedExit)
	}
	return err
}

func waitManagedProcess(pid int, dir *os.Root, wait4 func(int, *syscall.WaitStatus, int, *syscall.Rusage) (int, error)) (int, error) {
	var status syscall.WaitStatus
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	group := -pid
	stopSent := false
	for {
		observed, err := wait4(pid, &status, syscall.WNOHANG|syscall.WUNTRACED, nil)
		if err != nil {
			return -3, err
		}
		if observed != 0 && !stopped(status) {
			code := status.ExitStatus()
			if status.Signaled() {
				return -1, &ExitError{Code: -1, Signal: status.Signal()}
			}
			if code != 0 {
				return code, &ExitError{Code: code}
			}
			return 0, nil
		}
		if !stopSent {
			if _, err := dir.Stat(ManagedStop); err == nil {
				_ = syscall.Kill(group, syscall.SIGKILL)
				stopSent = true
			}
		}
		if observed != 0 && !stopSent {
			_ = syscall.Kill(group, syscall.SIGCONT)
		}
		<-tick.C
	}
}

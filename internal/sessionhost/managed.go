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
	done := make(chan struct{})
	watched := make(chan struct{})
	var pid int
	err = runInTerminalWithStart(cmd, terminal, func() {
		pid = cmd.Process.Pid
		_ = dir.WriteFile(ManagedStarted, nil, 0600)
		go func() {
			defer close(watched)
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case <-tick.C:
					if _, err := dir.Stat(ManagedStop); err == nil {
						_ = cmd.Process.Kill()
						return
					}
				}
			}
		}()
	}, func() error {
		err := cmd.Wait()
		close(done)
		<-watched
		return err
	})
	code := 0
	if pid == 0 {
		code = -2
	} else {
		code = cmd.ProcessState.ExitCode()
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

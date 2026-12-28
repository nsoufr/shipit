package sessionhost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ServerGone reports evidence that the process pid, recorded as Shipit's
// tmux server, runs no more: the system has no such process, keeps only the
// entry of one that exited, or gave the ID to a process that is not a tmux
// server of Shipit. That is read from the process's command line and not
// from when it started: the clock can change, and the record of a reopened
// run is written before its server starts. Without that evidence, and for
// an unknown pid, it reports false.
func ServerGone(pid int) bool {
	if pid <= 0 {
		return false
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) || otherProcess("/proc", pid)
}

// otherProcess reports that a live pid cannot be Shipit's tmux server. proc
// is Linux's process directory; where it does not describe pid, ps does.
func otherProcess(proc string, pid int) bool {
	dir := filepath.Join(proc, strconv.Itoa(pid))
	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "stat")))
	if err != nil {
		command := ProcessCommands()[pid]
		return command != "" && !mayServe(command)
	}
	// The command name is in parentheses, and the state follows it.
	stat := string(data)
	open, end := strings.Index(stat, "("), strings.LastIndex(stat, ") ")
	if open < 0 || end < open {
		return false
	}
	if strings.HasPrefix(stat[end+2:], "Z") {
		return true
	}
	line, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "cmdline")))
	if err != nil {
		return false
	}
	// A kernel thread has no arguments, only its name.
	command := strings.ReplaceAll(string(line), "\x00", " ")
	if command == "" {
		command = stat[open : end+1]
	}
	return !mayServe(command)
}

// mayServe reports whether a command line can be that of a tmux server on a
// Shipit socket. The server keeps the arguments of the client that started
// it, which name the socket, unless tmux replaced them with its title. A
// name in parentheses is a process whose arguments could not be read.
func mayServe(command string) bool {
	return strings.Contains(command, "/"+socketName) || strings.HasPrefix(command, "tmux: ") || strings.HasPrefix(command, "(tmux")
}

// ProcessCommands lists the command lines of the processes ps shows, by
// process ID, or nothing when ps fails. ps escapes control characters, so
// each process has one line.
func ProcessCommands() map[int]string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return processCommands(ctx)
}

func processCommands(ctx context.Context) map[int]string {
	// macOS has ps there for sure, whatever the PATH of the daemon.
	out, err := exec.CommandContext(ctx, "/bin/ps", "-axww", "-o", "pid=", "-o", "command=").Output()
	commands := map[int]string{}
	if err != nil {
		return commands
	}
	for line := range strings.Lines(string(out)) {
		id, command, _ := strings.Cut(strings.TrimSpace(line), " ")
		if pid, err := strconv.Atoi(id); err == nil {
			commands[pid] = command
		}
	}
	return commands
}

package sessionhost

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// The system gives the ID of a server that ended to another process, also
// one of another user, such as the process 1 of every system.
func TestTask81AReusedProcessIDIsNotTheServer(t *testing.T) {
	other := exec.Command("/bin/sleep", "600")
	ok(t, other.Start())
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	for _, pid := range []int{other.Process.Pid, os.Getpid(), 1} {
		if !ServerGone(pid) || !otherProcess(t.TempDir(), pid) {
			t.Errorf("process %d holds the record of a server that ended", pid)
		}
	}
	// ps knows no such process: nothing is concluded from that.
	if otherProcess(t.TempDir(), 1<<30) {
		t.Error("a process ps does not show was taken for another process")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got := processCommands(canceled); len(got) != 0 {
		t.Errorf("a ps that failed listed %d processes", len(got))
	}
}

func TestTask81LinuxProcessesThatMayBeTheServer(t *testing.T) {
	for name, tc := range map[string]struct {
		stat, cmdline string
		other         bool
	}{
		"server":              {"7 (tmux: server) S 1", "/usr/bin/tmux\x00-u\x00-S\x00/run/shipit/tmux.sock\x00new-session\x00", false},
		"server with a title": {"7 (tmux) S 1", "tmux: server (/run/shipit/tm\x00", false},
		"server ending":       {"7 (tmux: server) S 1", "", false},
		"exited server":       {"7 (tmux: server) Z 1", "", true},
		"person's server":     {"7 (tmux: server) S 1", "tmux\x00new\x00-s\x00work\x00", true},
		"kernel thread":       {"7 (kworker/0:1) I 2", "", true},
		"odd name":            {"7 (a) S (b) R 2", "a) S (b\x00", true},
		"unreadable stat":     {"7", "sleep\x00", false},
		"no command line":     {"7 (sleep) S 1", "missing", false},
	} {
		t.Run(name, func(t *testing.T) {
			proc := t.TempDir()
			dir := filepath.Join(proc, strconv.Itoa(7))
			ok(t, os.Mkdir(dir, 0o700))
			ok(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(tc.stat), 0o600))
			if tc.cmdline != "missing" {
				ok(t, os.WriteFile(filepath.Join(dir, "cmdline"), []byte(tc.cmdline), 0o600))
			}
			if got := otherProcess(proc, 7); got != tc.other {
				t.Errorf("another process: %v, want %v", got, tc.other)
			}
		})
	}
	// ps shows only the name of a process whose arguments it cannot read.
	if !mayServe("(tmux)") || mayServe("(sleep)") {
		t.Error("a name in parentheses was misread")
	}
}

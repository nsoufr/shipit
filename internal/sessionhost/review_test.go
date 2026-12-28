package sessionhost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// serverPID asks tmux itself for the process ID of the host's server.
func serverPID(t *testing.T, host *Tmux) int {
	t.Helper()
	argv, err := host.argv("display-message", "-p", "#{pid}")
	ok(t, err)
	out, err := exec.Command(argv[0], argv[1:]...).Output()
	ok(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	ok(t, err)
	return pid
}

// Task 76 review, D3 and D4. What the daemon concludes from tmux is
// durable, so Sessions and Kill keep apart a server that answered, a
// socket no server listens on and a tmux that could not be asked. List,
// which is what a person sees, stays as lenient as it was.
func TestTask76ReviewTmuxSaysWhatItKnows(t *testing.T) {
	host, runtime := newTmux(t)
	dir := shortDir(t)
	socket := filepath.Join(runtime, "tmux.sock")
	ctx := t.Context()
	// No server yet: nothing is found, for that reason, and none is started.
	if sessions, err := host.Sessions(ctx); sessions != nil || !errors.Is(err, ErrNoServer) {
		t.Fatalf("sessions without a server: %v %v", sessions, err)
	}
	if err := host.Kill(ctx, "shipit-unknown"); !errors.Is(err, ErrNoServer) || !errors.Is(err, ErrNotFound) {
		t.Fatalf("kill without a server: %v", err)
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("asking started a server: %v", err)
	}
	sleeper := harness(t, dir, "sleeper", "exec sleep 60\n")
	first, err := host.Start(ctx, Spec{Dir: dir, Argv: []string{sleeper}, Labels: labels})
	ok(t, err)
	second, err := host.Start(ctx, Spec{Dir: dir, Argv: []string{sleeper}, Labels: labels})
	ok(t, err)
	// A start and a listing name the server process the session runs on.
	pid := serverPID(t, host)
	sessions, err := host.Sessions(ctx)
	ok(t, err)
	if first.Server != pid || second.Server != pid || len(sessions) != 2 || sessions[0].Server != pid || sessions[1].Server != pid {
		t.Fatalf("server %d: started %+v %+v, listed %+v", pid, first, second, sessions)
	}
	if listed, err := host.List(ctx); err != nil || len(listed) != 2 || listed[0] != sessions[0] || listed[1] != sessions[1] {
		t.Fatalf("list %+v %v, sessions %+v", listed, err, sessions)
	}
	// The server answers that it has no such session: not found, and not
	// for the lack of a server.
	if err := host.Kill(ctx, "shipit-unknown"); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrNoServer) {
		t.Fatalf("kill of an unknown session: %v", err)
	}
	ok(t, host.Kill(ctx, second.ID))

	// tmux leaves PATH while the session runs: nothing can be asked, so
	// nothing is concluded. The session is not "not found".
	path := os.Getenv("PATH")
	t.Setenv("PATH", dir)
	if _, err := host.Sessions(ctx); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNotFound) {
		t.Fatalf("sessions without tmux: %v", err)
	}
	if err := host.Kill(ctx, first.ID); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNotFound) {
		t.Fatalf("kill without tmux: %v", err)
	}
	if _, err := host.List(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("list without tmux: %v", err)
	}
	t.Setenv("PATH", path)

	// A tmux that cannot connect for another reason could not be asked
	// either. A person's listing shows no sessions, as before.
	real, err := exec.LookPath("tmux")
	ok(t, err)
	harness(t, dir, "tmux", `case "$*" in *kill-server*) exec `+real+` "$@" ;; esac
echo "error connecting to $3 (Permission denied)" >&2
exit 1
`)
	t.Setenv("PATH", dir)
	if _, err := host.Sessions(ctx); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("sessions on a socket that refuses this user: %v", err)
	}
	if err := host.Kill(ctx, first.ID); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("kill on a socket that refuses this user: %v", err)
	}
	if listed, err := host.List(ctx); listed != nil || err != nil {
		t.Fatalf("list on a socket that refuses this user: %v %v", listed, err)
	}
	t.Setenv("PATH", path)

	// The socket path is moved away while the server and the session keep
	// running. tmux has no server there, which says nothing about the
	// server process: it is still running.
	ok(t, os.Rename(socket, socket+".moved"))
	if _, err := host.Sessions(ctx); !errors.Is(err, ErrNoServer) {
		t.Fatalf("sessions without the socket: %v", err)
	}
	if err := host.Kill(ctx, first.ID); !errors.Is(err, ErrNoServer) {
		t.Fatalf("kill without the socket: %v", err)
	}
	if ServerGone(pid) {
		t.Fatalf("server %d is running and was reported gone", pid)
	}
	// A file at the path that is no listening socket: tmux names the
	// missing server or the refused connection.
	ok(t, os.WriteFile(socket, nil, 0o600))
	if _, err := host.Sessions(ctx); err == nil || errors.Is(err, ErrUnavailable) {
		t.Fatalf("sessions on a file that is no socket: %v", err)
	}
	ok(t, os.Remove(socket))
	ok(t, os.Rename(socket+".moved", socket))
	if sessions, err = host.Sessions(ctx); err != nil || len(sessions) != 1 || sessions[0].ID != first.ID {
		t.Fatalf("sessions with the socket back: %+v %v", sessions, err)
	}

	// The server ends with its last session: its process is gone, which is
	// the evidence that every session it ran ended.
	ok(t, host.Kill(ctx, first.ID))
	deadline := time.Now().Add(10 * time.Second)
	for !ServerGone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("server %d was not reported gone after its last session ended", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := host.Sessions(ctx); !errors.Is(err, ErrNoServer) {
		t.Fatalf("sessions after the server ended: %v", err)
	}
}

// What tmux says decides the answer, not that it failed.
func TestTask76ReviewTmuxAnswers(t *testing.T) {
	failed := errors.New("exit status 1")
	for stderr, want := range map[string]error{
		"no server running on /run/tmux.sock":                            ErrNoServer,
		"error connecting to /run/tmux.sock (No such file or directory)": ErrNoServer,
		"can't find session: =shipit-x":                                  ErrNotFound,
	} {
		if err := answer(&tmuxError{err: failed, stderr: stderr}); !errors.Is(err, want) || !errors.Is(err, ErrNotFound) || !errors.Is(err, failed) {
			t.Errorf("%q answered %v", stderr, err)
		}
	}
	if err := answer(&tmuxError{err: failed, stderr: "can't find session: =shipit-x"}); errors.Is(err, ErrNoServer) {
		t.Errorf("a missing session read as a missing server: %v", err)
	}
	for _, stderr := range []string{"error connecting to /run/tmux.sock (Permission denied)", "error connecting to /run/tmux.sock (Connection timed out)",
		"server exited unexpectedly", "lost server", ""} {
		if err := answer(&tmuxError{err: failed, stderr: stderr}); errors.Is(err, ErrNotFound) || !errors.Is(err, failed) {
			t.Errorf("%q answered %v", stderr, err)
		}
	}
	if err := answer(ErrUnavailable); err != ErrUnavailable {
		t.Errorf("a tmux that did not run answered %v", err)
	}
	if err := answer(context.DeadlineExceeded); errors.Is(err, ErrNotFound) {
		t.Errorf("a tmux that did not answer in time: %v", err)
	}
}

// ServerGone needs evidence: no such process, one that exited and was not
// collected, or one that is no tmux server of Shipit, never an unknown
// process ID and never the server itself, reachable or not.
func TestTask76ReviewServerGoneNeedsEvidence(t *testing.T) {
	host, runtime := newTmux(t)
	dir := shortDir(t)
	started, err := host.Start(t.Context(), Spec{Dir: dir, Argv: []string{harness(t, dir, "sleeper", "exec sleep 60\n")}, Labels: labels})
	ok(t, err)
	socket := filepath.Join(runtime, "tmux.sock")
	ok(t, os.Rename(socket, socket+".moved"))
	for _, pid := range []int{0, -1, started.Server} {
		if ServerGone(pid) {
			t.Errorf("process %d reported gone", pid)
		}
	}
	// ps, which macOS needs, says the same as /proc.
	if otherProcess(t.TempDir(), started.Server) || ProcessCommands()[started.Server] == "" {
		t.Errorf("ps shows the server as %q", ProcessCommands()[started.Server])
	}
	ok(t, os.Rename(socket+".moved", socket))
	// A process that exited and that nobody collected yet is gone.
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	ok(t, cmd.Start())
	pid := cmd.Process.Pid
	deadline := time.Now().Add(10 * time.Second)
	for !ServerGone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("exited process %d was not reported gone", pid)
		}
		time.Sleep(time.Millisecond)
	}
	// And so is one the system no longer knows.
	ok(t, cmd.Wait())
	if !ServerGone(pid) {
		t.Fatalf("collected process %d was not reported gone", pid)
	}
}

// Task 76 review, D2. A start that failed after tmux was asked to create
// the session names the session, which may exist; one tmux refused for a
// name that is taken, or never ran for, created nothing.
func TestTask76ReviewStartSaysWhenASessionMayExist(t *testing.T) {
	host, runtime := newTmux(t)
	dir := shortDir(t)
	ctx := t.Context()
	sleeper := harness(t, dir, "sleeper", "exec sleep 60\n")
	run := labels
	run.Run, run.Kind = "run_0123456789abcdef0123456789abcdef", "build"
	first, err := host.Start(ctx, Spec{Dir: dir, Argv: []string{sleeper}, Labels: run})
	ok(t, err)
	// The launcher takes its launch file before the next start, which
	// writes and removes the file of the same run name.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if entries, err := os.ReadDir(filepath.Join(runtime, "sessions")); err == nil && len(entries) == 0 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the run's launch file was not taken: %v %v", entries, err)
		}
	}
	// The name of a run is fixed: tmux refuses a second session under it.
	if got, err := host.Start(ctx, Spec{Dir: dir, Argv: []string{sleeper}, Labels: run}); err == nil || errors.Is(err, ErrUncertain) || got != (Session{}) {
		t.Fatalf("a duplicate start: %+v %v", got, err)
	}
	// A tmux client that fails after the server created the session.
	real, err := exec.LookPath("tmux")
	ok(t, err)
	bin := shortDir(t)
	harness(t, bin, "tmux", real+` "$@"; status=$?
case " $* " in *" new-session "*) exit 1 ;; esac
exit $status
`)
	path := os.Getenv("PATH")
	t.Setenv("PATH", bin)
	got, err := host.Start(ctx, Spec{Dir: dir, Argv: []string{sleeper}, Labels: labels})
	t.Setenv("PATH", path)
	if !errors.Is(err, ErrUncertain) || got != (Session{ID: "shipit-01234567-claude-1", Labels: labels, Dir: dir}) {
		t.Fatalf("a start that failed after the session was created: %+v %v", got, err)
	}
	if first.Server != serverPID(t, host) {
		t.Fatalf("the run's session is on server %d", first.Server)
	}
	// The launch file is gone: a session that did not read it yet has
	// nothing to run.
	if entries, _ := os.ReadDir(filepath.Join(runtime, "sessions")); len(entries) != 0 {
		t.Fatalf("the failed start left %v", entries)
	}
	// Without tmux nothing was asked, so nothing may exist.
	t.Setenv("PATH", dir)
	if got, err := host.Start(ctx, Spec{Dir: dir, Argv: []string{sleeper}, Labels: labels}); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUncertain) || got != (Session{}) {
		t.Fatalf("a start without tmux: %+v %v", got, err)
	}
}

// Task 76 review, D1. A tmux client whose context ended is killed, and
// what it left running with its output open does not keep the caller.
func TestTask76ReviewTmuxClientIsBounded(t *testing.T) {
	runtime, bin := shortDir(t), shortDir(t)
	self, err := os.Executable()
	ok(t, err)
	host := NewTmux(runtime, []string{self, "session-exec"})
	ok(t, os.WriteFile(filepath.Join(runtime, "tmux.sock"), nil, 0o600))
	// The client starts a process that keeps its output open, and hangs.
	harness(t, bin, "tmux", "/bin/sleep 8 &\n/bin/sleep 8\n")
	t.Setenv("PATH", bin)
	for name, ask := range map[string]func(context.Context) error{
		"sessions": func(ctx context.Context) error { _, err := host.Sessions(ctx); return err },
		"list":     func(ctx context.Context) error { _, err := host.List(ctx); return err },
		"kill":     func(ctx context.Context) error { return host.Kill(ctx, "shipit-x") },
		"start": func(ctx context.Context) error {
			_, err := host.Start(ctx, Spec{Dir: runtime, Argv: []string{self}, Labels: labels})
			return err
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		began := time.Now()
		err := ask(ctx)
		cancel()
		if took := time.Since(began); err == nil || errors.Is(err, ErrNotFound) || took < 100*time.Millisecond || took > 5*time.Second {
			t.Errorf("%s on a tmux that does not answer: %v after %v", name, err, took)
		}
	}
}

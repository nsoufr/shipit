package sessionhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestMain(m *testing.M) {
	// tmux runs this test binary as the launcher of every test session.
	if len(os.Args) == 3 && os.Args[1] == "session-exec" {
		err := Launch(os.Args[2], Terminal{os.Stdin, os.Stdout, os.Stderr})
		var exit *ExitError
		switch {
		case errors.As(err, &exit) && exit.Code > 0:
			os.Exit(exit.Code)
		case err != nil:
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// shortDir is a private directory with a short path, so a socket in it fits
// sockaddr_un on every platform.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sh")
	ok(t, err)
	dir, err = filepath.EvalSymlinks(dir)
	ok(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// harness writes a synthetic harness script. It never calls a model.
func harness(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	ok(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700))
	return path
}

// newTmux is a tmux host on a temporary dedicated socket whose launcher is
// this test binary. It kills its server when the test ends.
func newTmux(t *testing.T) (*Tmux, string) {
	t.Helper()
	t.Setenv("TERM", "xterm-256color")
	runtime := shortDir(t)
	self, err := os.Executable()
	ok(t, err)
	host := NewTmux(runtime, []string{self, "session-exec"})
	if err := host.Available(); err != nil {
		t.Fatalf("tmux 3 or later must be on PATH for the tmux host tests: %v", err)
	}
	t.Cleanup(func() {
		if argv, err := host.argv("kill-server"); err == nil {
			_ = exec.Command(argv[0], argv[1:]...).Run()
		}
	})
	return host, runtime
}

// terminal is a pseudo-terminal for a session. Its screen output is kept
// and keys are written to it.
type terminal struct {
	Terminal
	master *os.File
	mu     sync.Mutex
	screen bytes.Buffer
}

func newTerminal(t *testing.T) *terminal {
	t.Helper()
	master, slave, err := pty.Open()
	ok(t, err)
	ok(t, pty.Setsize(master, &pty.Winsize{Rows: 24, Cols: 100}))
	term := &terminal{Terminal: Terminal{slave, slave, slave}, master: master}
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := master.Read(buffer)
			term.mu.Lock()
			term.screen.Write(buffer[:n])
			term.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	// A blocked read of the master is not interrupted by Close on every
	// platform, so the reader is left to end with the process.
	t.Cleanup(func() {
		_ = slave.Close()
		_ = master.Close()
	})
	return term
}

func (term *terminal) shown() string {
	term.mu.Lock()
	defer term.mu.Unlock()
	return term.screen.String()
}

// await waits until a file holds want.
func await(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, _ := os.ReadFile(path)
		if strings.Contains(string(data), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s holds %q, want %q", path, data, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type attached struct {
	ending Ending
	err    error
}

func attach(host Host, id string, term Terminal) chan attached {
	result := make(chan attached, 1)
	go func() {
		ending, err := host.Attach(context.Background(), id, term)
		result <- attached{ending, err}
	}()
	return result
}

func finished(t *testing.T, result chan attached) attached {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("attach did not return")
	}
	return attached{}
}

var labels = Labels{Project: strings.Repeat("ab", 32), Task: "0123456789abcdef0123456789abcdef", Harness: "claude", Kind: "shipit-shape"}

// Every host refuses the same invalid specs before anything starts.
func TestHostsRefuseInvalidSpecs(t *testing.T) {
	tmux, _ := newTmux(t)
	dir := shortDir(t)
	valid := Spec{Dir: dir, Argv: []string{"/bin/true"}, Labels: labels}
	for name, host := range map[string]Host{"tmux": tmux, "foreground": NewForeground()} {
		for _, change := range []func(*Spec){
			func(s *Spec) { s.Dir = "relative" },
			func(s *Spec) { s.Dir = dir + "/line\nbreak" },
			func(s *Spec) { s.Argv = nil },
			func(s *Spec) { s.Argv = []string{"true"} },
			func(s *Spec) { s.Labels.Task = "" },
			func(s *Spec) { s.Labels.Kind = "-option" },
			func(s *Spec) { s.Labels.Harness = "Claude" },
			func(s *Spec) { s.Labels.Project = strings.Repeat("a", 65) },
			func(s *Spec) { s.Labels.Kind = "a;b" },
			func(s *Spec) { s.Labels.Phase = "unsafe|phase" },
			func(s *Spec) { s.Labels.Conversation = "-x" },
		} {
			spec := valid
			spec.Labels = labels
			change(&spec)
			if _, err := host.Start(t.Context(), spec); !errors.Is(err, ErrSpec) {
				t.Errorf("%s started %+v: %v", name, spec, err)
			}
		}
		if err := host.Available(); err != nil {
			t.Errorf("%s unavailable: %v", name, err)
		}
		if err := host.Kill(t.Context(), "shipit-unknown"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s killed an unknown session: %v", name, err)
		}
	}
	if sessions, err := tmux.List(t.Context()); len(sessions) != 0 || err != nil {
		t.Fatalf("refused specs started %v %v", sessions, err)
	}
}

// A foreground session runs in this terminal when attached and reports how
// its process ended. Nothing keeps running, so it lists nothing.
func TestForegroundRunsUntilExit(t *testing.T) {
	dir := shortDir(t)
	host := NewForeground()
	log := filepath.Join(dir, "log")
	script := harness(t, dir, "fixture", `{ pwd -P; printf '%s|' "$#" "$1" "$FIXTURE"; } > "`+log+`"
[ -t 0 ] && echo on-a-terminal >> "`+log+`"
exit "$2"
`)
	term := newTerminal(t)
	run := func(code string) (Session, attached) {
		t.Helper()
		session, err := host.Start(t.Context(), Spec{Dir: dir, Argv: []string{script, "a prompt; $(no shell)", code},
			Env: []string{"FIXTURE=kept"}, Labels: labels})
		ok(t, err)
		if listed, err := host.List(t.Context()); listed != nil || err != nil {
			t.Fatalf("foreground listed %v %v", listed, err)
		}
		return session, finished(t, attach(host, session.ID, term.Terminal))
	}
	session, got := run("0")
	if got != (attached{Exited, nil}) || session.Labels != labels || session.Dir != dir || time.Since(session.Started) > time.Minute {
		t.Fatalf("session %+v ended %+v", session, got)
	}
	await(t, log, dir+"\n2|a prompt; $(no shell)|kept|on-a-terminal")
	_, got = run("3")
	var exit *ExitError
	if got.ending != Exited || !errors.As(got.err, &exit) || exit.Code != 3 || exit.Error() != "session exited with status 3" {
		t.Fatalf("failed session ended %+v", got)
	}
	// An attached or killed session is gone.
	if _, err := host.Attach(t.Context(), session.ID, term.Terminal); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reattached a finished foreground session: %v", err)
	}
	pending, err := host.Start(t.Context(), Spec{Dir: dir, Argv: []string{script}, Labels: labels})
	ok(t, err)
	ok(t, host.Kill(t.Context(), pending.ID))
	if err := host.Kill(t.Context(), pending.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("killed twice: %v", err)
	}
}

// Without a terminal the session runs in its own process group with the
// given files, a signal is reported, and an executable that cannot start
// is not an exit status.
func TestForegroundWithoutATerminal(t *testing.T) {
	dir := shortDir(t)
	host := NewForeground()
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	ok(t, err)
	defer func() { _ = null.Close() }()
	run := func(argv ...string) error {
		t.Helper()
		session, err := host.Start(t.Context(), Spec{Dir: dir, Argv: argv, Labels: labels})
		ok(t, err)
		_, err = host.Attach(t.Context(), session.ID, Terminal{null, null, null})
		return err
	}
	group := filepath.Join(dir, "group")
	ok(t, run(harness(t, dir, "group", `ps -o pgid= -p $$ | tr -d ' ' > "`+group+`"; echo $$ >> "`+group+`"`)))
	data, err := os.ReadFile(group)
	ok(t, err)
	if ids := strings.Fields(string(data)); len(ids) != 2 || ids[0] != ids[1] {
		t.Fatalf("not its own process group: %q", data)
	}
	var exit *ExitError
	if err := run(harness(t, dir, "signal", "kill -TERM $$\n")); !errors.As(err, &exit) || exit.Code != -1 ||
		exit.Signal != syscall.SIGTERM || exit.Error() != "session ended by terminated" {
		t.Fatalf("signal: %v", err)
	}
	if err := run(filepath.Join(dir, "missing")); err == nil || errors.As(err, &exit) {
		t.Fatalf("missing executable: %v", err)
	}
}

// Ctrl-Z stops the harness. Shipit is no job-control shell and would wait
// forever, so the stopped harness is continued and runs to its end.
func TestStoppedSessionIsContinued(t *testing.T) {
	dir := shortDir(t)
	host := NewForeground()
	resumed := filepath.Join(dir, "resumed")
	session, err := host.Start(t.Context(), Spec{Dir: dir, Labels: labels,
		Argv: []string{harness(t, dir, "stop", `kill -STOP $$; echo resumed > "`+resumed+`"`)}})
	ok(t, err)
	term := newTerminal(t)
	if got := finished(t, attach(host, session.ID, term.Terminal)); got != (attached{Exited, nil}) {
		t.Fatalf("stopped harness ended %+v: %v", got, got.err)
	}
	await(t, resumed, "resumed")
	// Waiting on a process that is not a child fails instead of hanging.
	if err := wait(os.Getpid()); !errors.Is(err, syscall.ECHILD) {
		t.Fatalf("wait on a non-child: %v", err)
	}
}

// A tmux session keeps running after the person detaches, lists with its
// labels, can be attached again and ends with its harness.
func TestTmuxSessionDetachReattachAndExit(t *testing.T) {
	host, runtime := newTmux(t)
	dir := shortDir(t)
	log := filepath.Join(dir, "log")
	script := harness(t, dir, "fixture", `{ pwd -P; printf '%s|' "$#" "$1" "$FIXTURE" "$TERM"; printf '%s\n' "$TMUX"; } > "`+log+`"
while read line; do
	[ "$line" = done ] && exit 0
	echo "got $line" >> "`+log+`"
done
`)
	// The person's own tmux session is neither used nor joined.
	t.Setenv("TMUX", "/tmp/the-persons-tmux,1,0")
	prompt := strings.Repeat("x", 40<<10) + "; $(no shell) #{session_name}"
	spec := Spec{Dir: dir, Argv: []string{script, prompt}, Env: []string{"FIXTURE=kept", "TERM=bogus", "TMUX=/tmp/the-persons-tmux,1,0"},
		Labels: labels, Title: "task 01234567 · Claude #[bg=red]"}
	session, err := host.Start(t.Context(), spec)
	ok(t, err)
	if session.ID != "shipit-01234567-claude-1" || session.Labels != labels || session.Dir != dir {
		t.Fatalf("started %+v", session)
	}
	await(t, log, "|kept|")
	data, _ := os.ReadFile(log)
	if want := dir + "\n1|" + prompt + "|kept|"; !strings.HasPrefix(string(data), want) ||
		strings.Contains(string(data), "bogus") || !strings.Contains(string(data), filepath.Join(runtime, "tmux.sock")) {
		t.Fatalf("harness ran with %q", data)
	}
	// The launch file is gone once the session starts.
	if entries, _ := os.ReadDir(filepath.Join(runtime, "sessions")); len(entries) != 0 {
		t.Fatalf("launch files left: %v", entries)
	}
	listed, err := host.List(t.Context())
	ok(t, err)
	if len(listed) != 1 || listed[0].ID != session.ID || listed[0].Labels != labels || listed[0].Dir != dir ||
		listed[0].Started.After(time.Now()) || time.Since(listed[0].Started) > time.Minute {
		t.Fatalf("listed %+v", listed)
	}

	term := newTerminal(t)
	result := attach(host, session.ID, term.Terminal)
	waitShown(t, term, "Shift+← returns to Shipit")
	if !strings.Contains(term.shown(), "task 01234567 · Claude #[bg=red]") {
		t.Fatalf("status line %q", term.shown())
	}
	_, err = io.WriteString(term.master, "hello\r")
	ok(t, err)
	await(t, log, "got hello")
	// This synthetic PTY does not answer tmux's terminal queries. Give the
	// client time to settle before sending Shift+Left.
	time.Sleep(500 * time.Millisecond)
	_, err = io.WriteString(term.master, "\x1b[1;2D")
	ok(t, err)
	if got := finished(t, result); got != (attached{Detached, nil}) {
		t.Fatalf("Shift+Left returned %+v", got)
	}
	// Still running, it is attached again. Each attach runs tmux as the
	// session leader of its terminal, which ends with it, so every attach
	// gets a fresh terminal. The prefix and d still detach.
	term = newTerminal(t)
	result = attach(host, session.ID, term.Terminal)
	waitShown(t, term, "Shift+← returns to Shipit")
	_, err = io.WriteString(term.master, "between\r")
	ok(t, err)
	await(t, log, "got between")
	// tmux kept the chord; the harness never read it.
	if data, _ := os.ReadFile(log); strings.Contains(string(data), "1;2") {
		t.Fatalf("the harness read the return chord: %q", data)
	}
	// This synthetic PTY does not answer tmux's terminal queries. Let the
	// client settle, then type the prefix and command as separate keys.
	time.Sleep(500 * time.Millisecond)
	_, err = io.WriteString(term.master, "\x02")
	ok(t, err)
	time.Sleep(100 * time.Millisecond)
	_, err = io.WriteString(term.master, "d")
	ok(t, err)
	if got := finished(t, result); got != (attached{Detached, nil}) {
		t.Fatalf("detach returned %+v", got)
	}
	// It ends with its harness.
	term = newTerminal(t)
	result = attach(host, session.ID, term.Terminal)
	waitShown(t, term, "Shift+← returns to Shipit")
	_, err = io.WriteString(term.master, "again\r")
	ok(t, err)
	await(t, log, "got again")
	_, err = io.WriteString(term.master, "done\r")
	ok(t, err)
	if got := finished(t, result); got != (attached{Exited, nil}) {
		t.Fatalf("exit returned %+v", got)
	}
	if listed, err := host.List(t.Context()); len(listed) != 0 || err != nil {
		t.Fatalf("ended session listed %+v %v", listed, err)
	}
	// Attaching to a session that is gone returns at once.
	if got := finished(t, attach(host, session.ID, newTerminal(t).Terminal)); got != (attached{Exited, nil}) {
		t.Fatalf("attach to an ended session %+v", got)
	}
}

func TestTmuxSessionMouseWheelScrollsHistory(t *testing.T) {
	host, _ := newTmux(t)
	dir := shortDir(t)
	script := harness(t, dir, "fixture", `line=0
while [ "$line" -lt 100 ]; do
	echo "history line $line"
	line=$((line + 1))
done
read line
`)
	session, err := host.Start(t.Context(), Spec{Dir: dir, Argv: []string{script}, Labels: labels})
	ok(t, err)
	term := newTerminal(t)
	result := attach(host, session.ID, term.Terminal)
	waitShown(t, term, "history line 99")

	// Send a wheel-up event at column 10, row 10 using xterm SGR mouse reporting.
	// Tmux may still be waiting for terminal probe replies, so retry the event
	// until the pane scrolls or the deadline expires.
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err = io.WriteString(term.master, "\x1b[<64;10;10M")
		ok(t, err)
		position, err := host.run(t.Context(), "display-message", "-p", "-t", "="+session.ID+":", "#{scroll_position}")
		ok(t, err)
		if lines, _ := strconv.Atoi(strings.TrimSpace(position)); lines > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("wheel-up did not scroll pane history; tmux scroll position = %q", strings.TrimSpace(position))
		}
		time.Sleep(50 * time.Millisecond)
	}
	ok(t, host.Kill(t.Context(), session.ID))
	if got := finished(t, result); got != (attached{Exited, nil}) {
		t.Fatalf("ending the session returned %+v", got)
	}
}

func waitShown(t *testing.T, term *terminal, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(term.shown(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("terminal shows %q, want %q", term.shown(), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// List reports only labelled Shipit sessions, newest first; names count
// up per task and harness; Kill ends one.
func TestTmuxListsOnlyShipitSessionsAndKills(t *testing.T) {
	host, runtime := newTmux(t)
	dir := shortDir(t)
	if listed, err := host.List(t.Context()); listed != nil || err != nil {
		t.Fatalf("listed without a server: %v %v", listed, err)
	}
	if _, err := os.Stat(filepath.Join(runtime, "tmux.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("listing started a server: %v", err)
	}
	sleeper := harness(t, dir, "sleeper", "exec sleep 60\n")
	start := func(l Labels) Session {
		t.Helper()
		session, err := host.Start(t.Context(), Spec{Dir: dir, Argv: []string{sleeper}, Labels: l})
		ok(t, err)
		return session
	}
	first := start(labels)
	codex := labels
	codex.Harness, codex.Kind, codex.Conversation = "codex", "resume", "0199a213-81c0-7800-8aa1-bbab2a035a53"
	codex.Phase = "build_beta"
	codex.DispatchToken = "bdf15ef4-18d2-411e-b3f6-d17db862df05"
	other := start(codex)
	second := start(labels)
	if first.ID != "shipit-01234567-claude-1" || second.ID != "shipit-01234567-claude-2" || other.ID != "shipit-01234567-codex-1" {
		t.Fatalf("names %s %s %s", first.ID, second.ID, other.ID)
	}
	// Sessions without Shipit's labels or name on the same server are not Shipit's.
	argv, err := host.argv("set-option", "-u", "-t", "="+first.ID+":", "@shipit-phase", ";", "set-option", "-u", "-t", "="+first.ID+":", "@shipit-dispatch-token",
		";", "new-session", "-d", "-s", "persons", sleeper, ";", "new-session", "-d", "-s", "shipit-unlabelled", sleeper,
		";", "new-session", "-d", "-s", "shipit-badlabel", sleeper, ";", "set-option", "-t", "=shipit-badlabel:", "@shipit-task", "UPPER")
	ok(t, err)
	ok(t, exec.Command(argv[0], argv[1:]...).Run())
	listed, err := host.List(t.Context())
	ok(t, err)
	var ids []string
	for _, s := range listed {
		ids = append(ids, s.ID)
	}
	if !slices.IsSortedFunc(listed, newestFirst) || len(ids) != 3 || !slices.Contains(ids, first.ID) || !slices.Contains(ids, other.ID) || listed[slices.Index(ids, other.ID)].Labels != codex {
		t.Fatalf("listed %+v", listed)
	}
	if legacy := listed[slices.Index(ids, first.ID)]; legacy.Labels.Phase != "" || legacy.Labels.DispatchToken != "" || legacy.Dir != dir {
		t.Fatalf("session without the phase option: %+v", legacy)
	}
	ok(t, host.Kill(t.Context(), other.ID))
	if err := host.Kill(t.Context(), other.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("killed twice: %v", err)
	}
	listed, err = host.List(t.Context())
	ok(t, err)
	if len(listed) != 2 || slices.ContainsFunc(listed, func(s Session) bool { return s.ID == other.ID }) {
		t.Fatalf("after kill %+v", listed)
	}
}

// A caller can name a session: tmux then refuses a second one of that name
// for as long as the first lives.
func TestTask81TmuxStartsOneSessionPerGivenName(t *testing.T) {
	host, _ := newTmux(t)
	dir := shortDir(t)
	spec := Spec{Name: "shipit-resume-one", Dir: dir, Argv: []string{harness(t, dir, "sleeper", "exec sleep 60\n")}, Labels: labels}
	first, err := host.Start(t.Context(), spec)
	ok(t, err)
	if _, err := host.Start(t.Context(), spec); err == nil || errors.Is(err, ErrUncertain) {
		t.Fatalf("second session of the name: %v", err)
	}
	listed, err := host.List(t.Context())
	ok(t, err)
	if len(listed) != 1 || listed[0] != first || first.ID != spec.Name || first.Server <= 0 {
		t.Fatalf("started %+v, listed %+v", first, listed)
	}
	ok(t, host.Kill(t.Context(), spec.Name))
	again, err := host.Start(t.Context(), spec)
	ok(t, err)
	if again.ID != spec.Name {
		t.Fatalf("after the first ended: %+v", again)
	}
}

// A refused second start of a name must not touch the launch file of the
// session that is still starting. The launcher here waits a second before it
// reads its file, so the refused start always comes first.
func TestDuplicateNameLeavesStartingSessionLaunchable(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	runtime := shortDir(t)
	self, err := os.Executable()
	ok(t, err)
	host := NewTmux(runtime, []string{"/bin/sh", "-c", `sleep 1; exec "$0" "$@"`, self, "session-exec"})
	if err := host.Available(); err != nil {
		t.Fatalf("tmux 3 or later must be on PATH for the tmux host tests: %v", err)
	}
	t.Cleanup(func() {
		if argv, err := host.argv("kill-server"); err == nil {
			_ = exec.Command(argv[0], argv[1:]...).Run()
		}
	})
	dir := shortDir(t)
	spec := Spec{Name: "shipit-resume-slow", Dir: dir, Argv: []string{harness(t, dir, "sleeper", "exec sleep 60\n")}, Labels: labels}
	first, err := host.Start(t.Context(), spec)
	ok(t, err)
	if _, err := host.Start(t.Context(), spec); err == nil || errors.Is(err, ErrUncertain) {
		t.Fatalf("second session of the name: %v", err)
	}
	time.Sleep(3 * time.Second)
	listed, err := host.List(t.Context())
	ok(t, err)
	if len(listed) != 1 || listed[0].ID != first.ID {
		t.Fatalf("after the refused start, the starting session is gone: listed %+v", listed)
	}
}

// The order is newest first, then by name.
func TestSessionOrder(t *testing.T) {
	sessions := []Session{{ID: "shipit-a-claude-1", Started: time.Unix(1, 0)}, {ID: "shipit-a-claude-2", Started: time.Unix(2, 0)},
		{ID: "shipit-a-claude-3", Started: time.Unix(2, 0)}}
	slices.SortFunc(sessions, newestFirst)
	if sessions[0].ID != "shipit-a-claude-3" || sessions[1].ID != "shipit-a-claude-2" || sessions[2].ID != "shipit-a-claude-1" {
		t.Fatalf("order %v", sessions)
	}
}

// tmux reads an argument ending in ";" as the end of a command unless it is
// escaped, so every argument ending in one is escaped and nothing else is.
func TestTmuxArgumentsStayWhole(t *testing.T) {
	for in, want := range map[string]string{"a;": `a\;`, `a\;`: `a\\;`, ";": `\;`, "a;b": "a;b", "": "", "#{x}": "#{x}"} {
		if got := tmuxArg(in); got != want {
			t.Errorf("tmuxArg(%q) = %q, want %q", in, got, want)
		}
	}
	args := startArgs("shipit-1-claude-1", Spec{Dir: "/w;", Labels: labels, Title: "t#1\x1b;"}, []string{"/bin/launcher;", "/r/x.json"})
	if !reflect.DeepEqual(args[:7], []string{"new-session", "-d", "-P", "-F", "#{pid}", "-s", "shipit-1-claude-1"}) ||
		!reflect.DeepEqual(args[7:9], []string{`/bin/launcher\;`, "/r/x.json"}) || args[9] != ";" {
		t.Fatalf("start %q", args)
	}
	if !slices.Contains(args, `/w\;`) || !slices.Contains(args, " Shipit · t##1 ; · Shift+← returns to Shipit ") {
		t.Fatalf("options %q", args)
	}
	if n := strings.Count(strings.Join(args, "\x00"), "\x00;\x00"); n != 18 {
		t.Fatalf("%d separators in %q", n, args)
	}
}

// The tmux host is unavailable without tmux 3 or later on PATH, a launcher
// or a socket path that fits, and reports tmux failures.
func TestTmuxAvailabilityAndFailures(t *testing.T) {
	runtime, bin := shortDir(t), shortDir(t)
	self, err := os.Executable()
	ok(t, err)
	launcher := []string{self, "session-exec"}
	host := NewTmux(runtime, launcher)
	t.Setenv("PATH", bin)
	if err := host.Available(); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("without tmux: %v", err)
	}
	for _, unusable := range []*Tmux{NewTmux("/"+strings.Repeat("d", 100), launcher), NewTmux(runtime, nil), NewTmux(runtime, []string{"shipit"})} {
		if err := unusable.Available(); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%+v available: %v", unusable, err)
		}
	}
	term := newTerminal(t)
	if ending, err := host.Attach(t.Context(), "shipit-x", term.Terminal); ending != Exited || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("attach without tmux: %v %v", ending, err)
	}
	// A server socket without tmux cannot be listed or used.
	ok(t, os.WriteFile(filepath.Join(runtime, "tmux.sock"), nil, 0o600))
	if _, err := host.List(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("list without tmux: %v", err)
	}
	if _, err := host.Start(t.Context(), Spec{Dir: runtime, Argv: []string{self}, Labels: labels}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("start without tmux: %v", err)
	}
	// A fake tmux: an old version, then one that has no server and refuses
	// to start a session.
	harness(t, bin, "tmux", `case "$*" in
*-V) echo "tmux $FAKE_VERSION" ;;
*list-sessions*) echo "no server running on $3" >&2; exit 1 ;;
*) echo "refused $*" >&2; exit 1 ;;
esac
`)
	for version, available := range map[string]bool{"2.9a": false, "next-3.4": true, "3.3a": true, "master": false} {
		t.Setenv("FAKE_VERSION", version)
		if err := host.Available(); (err == nil) != available {
			t.Errorf("tmux %s available: %v", version, err)
		}
	}
	if listed, err := host.List(t.Context()); listed != nil || err != nil {
		t.Fatalf("list on a stale socket: %v %v", listed, err)
	}
	var refused *tmuxError
	if _, err := host.Start(t.Context(), Spec{Dir: runtime, Argv: []string{self}, Labels: labels}); !errors.As(err, &refused) ||
		!strings.Contains(err.Error(), "refused") || refused.Unwrap() == nil {
		t.Fatalf("refused start: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(runtime, "sessions")); len(entries) != 0 {
		t.Fatalf("refused start left %v", entries)
	}
	// A launch file that cannot be written is not started.
	ok(t, os.WriteFile(filepath.Join(runtime, "sessions-blocked"), nil, 0o600))
	blocked := NewTmux(runtime, launcher)
	blocked.specs = filepath.Join(runtime, "sessions-blocked", "x")
	if _, err := blocked.Start(t.Context(), Spec{Dir: runtime, Argv: []string{self}, Labels: labels}); err == nil {
		t.Fatal("started without a launch file")
	}
}

// The launcher removes its launch file, refuses an unusable one, and runs
// the harness with the pane's terminal variables.
func TestLaunchRunsTheLaunchFile(t *testing.T) {
	dir := shortDir(t)
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	ok(t, err)
	defer func() { _ = null.Close() }()
	term := Terminal{null, null, null}
	if err := Launch(filepath.Join(dir, "missing-dir", "x.json"), term); !errors.Is(err, ErrSpec) {
		t.Fatalf("missing directory: %v", err)
	}
	for name, content := range map[string]string{"bad.json": "{", "relative.json": `{"dir":"rel","argv":["/bin/true"]}`,
		"empty.json": `{"dir":"/","argv":[]}`, "argv.json": `{"dir":"/","argv":["true"]}`} {
		path := filepath.Join(dir, name)
		ok(t, os.WriteFile(path, []byte(content), 0o600))
		if err := Launch(path, term); !errors.Is(err, ErrSpec) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s kept", name)
		}
	}
	if err := Launch(filepath.Join(dir, "absent.json"), term); !errors.Is(err, ErrSpec) {
		t.Fatalf("absent file: %v", err)
	}
	log := filepath.Join(dir, "log")
	script := harness(t, dir, "env", `printf '%s|%s|%s|%s' "$TERM" "${TMUX-unset}" "${TMUX_PANE-unset}" "$KEEP" > "`+log+`"; exit 4`)
	path := filepath.Join(dir, "good.json")
	ok(t, os.WriteFile(path, []byte(`{"dir":"`+dir+`","argv":["`+script+`"],"env":["TERM=bogus","TMUX=persons","TMUX_PANE=%9","KEEP=yes"]}`), 0o600))
	t.Setenv("TERM", "screen")
	t.Setenv("TMUX", "/r/tmux.sock,1,0")
	t.Setenv("TMUX_PANE", "")
	ok(t, os.Unsetenv("TMUX_PANE"))
	var exit *ExitError
	if err := Launch(path, term); !errors.As(err, &exit) || exit.Code != 4 {
		t.Fatalf("launch: %v", err)
	}
	await(t, log, "screen|/r/tmux.sock,1,0|unset|yes")
}

func TestManagedTmuxSessionRecordsStartAndConfirmedExit(t *testing.T) {
	host, runtime := newTmux(t)
	dir := filepath.Join(runtime, "managed")
	ok(t, os.Mkdir(dir, 0700))
	script := harness(t, runtime, "interactive", "exec /bin/sleep 60")
	managed := labels
	managed.Run = "run_0123456789abcdef0123456789abcdef"
	spec := Spec{Dir: runtime, Argv: []string{script}, Labels: managed, StatusDir: dir}
	pane, err := host.Start(t.Context(), spec)
	ok(t, err)
	await(t, filepath.Join(dir, ManagedStarted), "")
	listed, err := host.List(t.Context())
	ok(t, err)
	if len(listed) != 1 || listed[0].ID != pane.ID || listed[0].Labels != managed {
		t.Fatalf("unexpected live sessions: %+v", listed)
	}
	ok(t, os.WriteFile(filepath.Join(dir, ManagedStop), nil, 0600))
	await(t, filepath.Join(dir, ManagedExit), "-1")
}

func TestManagedTmuxRejectedExecutable(t *testing.T) {
	host, runtime := newTmux(t)
	dir := filepath.Join(runtime, "managed")
	ok(t, os.Mkdir(dir, 0700))
	_, err := host.Start(t.Context(), Spec{Dir: runtime, Argv: []string{filepath.Join(runtime, "missing")}, Labels: labels, StatusDir: dir})
	ok(t, err)
	await(t, filepath.Join(dir, ManagedExit), "-2")
	if _, err := os.Stat(filepath.Join(dir, ManagedStarted)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// tmuxGlobal is the global environment of the host's tmux server, which
// every pane starts with.
func tmuxGlobal(t *testing.T, host *Tmux) string {
	t.Helper()
	out, err := host.run(t.Context(), "show-environment", "-g")
	ok(t, err)
	return out
}

// windowEnv is the environment of a new window in a session: what the
// server gives a pane, and so the session's launcher.
func windowEnv(t *testing.T, host *Tmux, dir, session string) string {
	t.Helper()
	dump := harness(t, dir, "dump-"+session, "env > "+filepath.Join(dir, "window-"+session+".tmp")+
		"\nmv "+filepath.Join(dir, "window-"+session+".tmp")+" "+filepath.Join(dir, "window-"+session)+"\n")
	_, err := host.run(t.Context(), "new-window", "-d", "-t", "="+session+":", dump)
	ok(t, err)
	await(t, filepath.Join(dir, "window-"+session), "PATH=")
	data, err := os.ReadFile(filepath.Join(dir, "window-"+session))
	ok(t, err)
	return string(data)
}

func TestEnvironmentKeepsShipitsOwnVariablesFromSessions(t *testing.T) {
	got := Environment([]string{"SHIPIT_BUILD_TOKEN_FIXTURE=secret", "SHIPIT_FLOW_CREDENTIAL=run", "SHIPIT_CONFIG_DIR=/c", "SHIPIT_DATA_DIR=/d",
		"SHIPIT_RUNTIME_DIR=/r", "SHIPIT_CLAUDE_CONFIG_DIR=/cc", "SHIPIT_CODEX_HOME=/ch", "SHIPIT_BIN=/b", "SHIPIT_RUNTIME_DIRX=x", "SHIPIT_=empty",
		"SHIPITX=kept", "shipit_lower=kept", "HOME=/h", "TMUX=kept here"})
	if want := []string{"SHIPIT_CONFIG_DIR=/c", "SHIPIT_DATA_DIR=/d", "SHIPIT_RUNTIME_DIR=/r", "SHIPIT_CLAUDE_CONFIG_DIR=/cc", "SHIPIT_CODEX_HOME=/ch",
		"SHIPITX=kept", "shipit_lower=kept", "HOME=/h", "TMUX=kept here"}; !slices.Equal(got, want) {
		t.Fatalf("environment %q, want %q", got, want)
	}
	if !Inherited("SHIPIT_RUNTIME_DIR") || !Inherited("HOME") || Inherited("SHIPIT_BUILD_TOKEN_FIXTURE") || Inherited("SHIPIT_FLOW_CREDENTIAL") {
		t.Fatal("the names a session inherits are wrong")
	}
}

// The process that starts Shipit's tmux server holds variables of its own:
// a released-build token, a run credential. The server copies its first
// client's environment into its global environment, which every pane and
// the launcher start with, so the client is given none of them.
func TestTmuxServerGetsNoVariableShipitKeepsToItself(t *testing.T) {
	t.Setenv("SHIPIT_BUILD_TOKEN_FIXTURE", "build-secret")
	t.Setenv("SHIPIT_FLOW_CREDENTIAL", "run-credential")
	t.Setenv("SHIPIT_RUNTIME_DIR", "/run/kept")
	t.Setenv("TASK76_SHELL", "kept")
	host, _ := newTmux(t)
	dir := shortDir(t)
	out := filepath.Join(dir, "session-env")
	session, err := host.Start(t.Context(), Spec{Dir: dir, Labels: labels, Env: []string{"PATH=" + os.Getenv("PATH"), "FROM_SPEC=1"},
		Argv: []string{harness(t, dir, "harness", "env > "+out+".tmp\nmv "+out+".tmp "+out+"\nexec sleep 60\n")}})
	ok(t, err)
	await(t, out, "FROM_SPEC=1")
	started, err := os.ReadFile(out)
	ok(t, err)
	for name, env := range map[string]string{"the server's global environment": tmuxGlobal(t, host),
		"a pane of the session": windowEnv(t, host, dir, session.ID), "the session's process": string(started)} {
		if strings.Contains(env, "SHIPIT_BUILD_TOKEN") || strings.Contains(env, "build-secret") ||
			strings.Contains(env, "SHIPIT_FLOW_CREDENTIAL") || strings.Contains(env, "run-credential") {
			t.Errorf("%s holds a variable Shipit keeps to itself:\n%s", name, env)
		}
	}
	// What the person's shell exported and the directory overrides stay.
	for _, env := range []string{tmuxGlobal(t, host), windowEnv(t, host, dir, session.ID)} {
		if !strings.Contains(env, "SHIPIT_RUNTIME_DIR=/run/kept\n") || !strings.Contains(env, "TASK76_SHELL=kept\n") {
			t.Errorf("the server lost the shell's variables:\n%s", env)
		}
	}
	// The session's process has exactly its spec's environment and the pane's.
	if strings.Contains(string(started), "TASK76_SHELL") || !strings.Contains(string(started), "TMUX_PANE=") {
		t.Errorf("the session's process environment:\n%s", started)
	}
}

// A server that an earlier Shipit started, or one whose first client had
// such a variable, holds it until it exits, which may be long after an
// upgrade. Starting a session removes them from its global environment
// first, so no new pane gets them.
func TestTmuxStartCleansAServerThatHoldsShipitsVariables(t *testing.T) {
	host, _ := newTmux(t)
	dir := shortDir(t)
	argv, err := host.argv("new-session", "-d", "-s", "earlier", "sleep 60")
	ok(t, err)
	server := exec.Command(argv[0], argv[1:]...)
	server.Env = append(clientEnv(), "SHIPIT_BUILD_TOKEN_FIXTURE=build-secret", "SHIPIT_FLOW_CREDENTIAL=run-credential",
		"SHIPIT_RUNTIME_DIR=/run/kept", "TASK76_SHELL=kept")
	if out, err := server.CombinedOutput(); err != nil {
		t.Fatalf("starting the earlier server: %v %s", err, out)
	}
	if before := tmuxGlobal(t, host); !strings.Contains(before, "SHIPIT_BUILD_TOKEN_FIXTURE=build-secret\n") {
		t.Fatalf("the earlier server does not hold the variable: %s", before)
	}
	session, err := host.Start(t.Context(), Spec{Dir: dir, Labels: labels, Argv: []string{harness(t, dir, "sleeper", "exec sleep 60\n")}})
	ok(t, err)
	for name, env := range map[string]string{"the server's global environment": tmuxGlobal(t, host), "a pane of the session": windowEnv(t, host, dir, session.ID)} {
		if strings.Contains(env, "SHIPIT_BUILD_TOKEN") || strings.Contains(env, "SHIPIT_FLOW_CREDENTIAL") || strings.Contains(env, "secret") ||
			!strings.Contains(env, "SHIPIT_RUNTIME_DIR=/run/kept\n") || !strings.Contains(env, "TASK76_SHELL=kept\n") {
			t.Errorf("%s after a start:\n%s", name, env)
		}
	}
}

package sessionhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// Tmux keeps sessions running on a tmux server of Shipit's own, reached
// through a socket in Shipit's runtime directory, so it never sees or
// changes the person's tmux server or sessions. The server reads no
// configuration file (-f /dev/null): Shipit sets the few options it needs
// on each session, so keys and the status line are the same everywhere.
// Shift+Left detaches without the prefix, so one key returns to
// Shipit from anywhere in a session. Shift is Shipit's only command
// modifier; tmux's own prefix and d still work but are not advertised.
// The server exits with its last session.
//
// A session's labels are tmux user options (@shipit-project, @shipit-task,
// @shipit-harness, @shipit-kind, @shipit-phase, @shipit-conversation,
// @shipit-dispatch-token and @shipit-dir), so List rebuilds them from tmux alone. Older sessions may
// have no phase label.
//
// The harness never passes through tmux arguments, which tmux limits to
// about 16 KiB in total and which its option and format parsing would
// read. Start writes the exact argument vector, environment and directory
// to a private launch file, and tmux runs the launcher with that file's
// path: shipit session-exec, which removes the file and runs the harness
// (see Launch).
type Tmux struct {
	socket   string
	specs    string
	launcher []string
}

// maxSocketPath keeps the socket path within sockaddr_un on macOS and Linux.
const maxSocketPath = 103

const namePrefix = "shipit-"

// ReturnKeys are the keys that leave a session running and return to
// Shipit, as people read them.
const ReturnKeys = "Shift+←"

// NewTmux uses the server socket runtimeDir/tmux.sock and keeps launch files
// in runtimeDir/sessions. launcher is the absolute command that runs a
// launch file, which Start appends as its last argument.
func NewTmux(runtimeDir string, launcher []string) *Tmux {
	return &Tmux{socket: filepath.Join(runtimeDir, "tmux.sock"), specs: filepath.Join(runtimeDir, "sessions"), launcher: launcher}
}

// Available checks for tmux 3 or later on PATH, a launcher and a socket path
// that fits.
func (t *Tmux) Available() error {
	if len(t.socket) > maxSocketPath || len(t.launcher) == 0 || !filepath.IsAbs(t.launcher[0]) {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := t.run(ctx, "-V")
	version := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(out), "tmux "), "next-")
	major, _, _ := strings.Cut(version, ".")
	if n, convErr := strconv.Atoi(major); err != nil || convErr != nil || n < 3 {
		return errors.Join(ErrUnavailable, err)
	}
	return nil
}

func (t *Tmux) Start(ctx context.Context, spec Spec) (Session, error) {
	if err := spec.validate(); err != nil {
		return Session{}, err
	}
	sessions, err := t.List(ctx)
	if err != nil {
		return Session{}, err
	}
	base := namePrefix + spec.Labels.Task[:min(8, len(spec.Labels.Task))] + "-" + spec.Labels.Harness + "-"
	n := 1
	for _, s := range sessions {
		if k, err := strconv.Atoi(strings.TrimPrefix(s.ID, base)); err == nil && k >= n {
			n = k + 1
		}
	}
	name := base + strconv.Itoa(n)
	if spec.Labels.Run != "" {
		name = namePrefix + spec.Labels.Run
	} else if spec.Name != "" {
		name = spec.Name
	}
	launch := filepath.Join(t.specs, name+".json")
	// The spec holds only strings, so it always encodes.
	data, _ := json.Marshal(launchSpec{Dir: spec.Dir, Argv: spec.Argv, Env: spec.Env, StatusDir: spec.StatusDir})
	err = os.MkdirAll(t.specs, 0o700)
	if err == nil {
		err = os.WriteFile(launch, data, 0o600)
	}
	var out string
	if err == nil {
		t.clean(ctx)
		out, err = t.run(ctx, startArgs(name, spec, append(slices.Clone(t.launcher), launch))...)
	}
	if err != nil {
		// Without its launch file a session that was created after all
		// has nothing to run.
		_ = os.Remove(launch)
		var asked *tmuxError
		if errors.As(err, &asked) && !strings.Contains(asked.stderr, "duplicate session") {
			return Session{ID: name, Labels: spec.Labels, Dir: spec.Dir}, errors.Join(ErrUncertain, err)
		}
		return Session{}, err
	}
	// new-session printed the server's process ID.
	server, _ := strconv.Atoi(strings.TrimSpace(out))
	return Session{ID: name, Labels: spec.Labels, Dir: spec.Dir, Started: time.Now().Truncate(time.Second), Server: server}, nil
}

// startArgs creates the detached session and configures it in one tmux
// command sequence, so the session is ready to attach when Start returns.
// new-session prints the process ID of the server (-P -F).
func startArgs(name string, spec Spec, command []string) []string {
	// set-option takes a pane target: the session's current pane.
	target := "=" + name + ":"
	title := strings.ReplaceAll(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, spec.Title), "#", "##")
	sequence := [][]string{
		append([]string{"new-session", "-d", "-P", "-F", "#{pid}", "-s", name}, command...),
		{"set-option", "-t", target, "@shipit-project", spec.Labels.Project},
		{"set-option", "-t", target, "@shipit-task", spec.Labels.Task},
		{"set-option", "-t", target, "@shipit-harness", spec.Labels.Harness},
		{"set-option", "-t", target, "@shipit-kind", spec.Labels.Kind},
		{"set-option", "-t", target, "@shipit-phase", spec.Labels.Phase},
		{"set-option", "-t", target, "@shipit-conversation", spec.Labels.Conversation},
		{"set-option", "-t", target, "@shipit-dispatch-token", spec.Labels.DispatchToken},
		{"set-option", "-t", target, "@shipit-run", spec.Labels.Run},
		{"set-option", "-t", target, "@shipit-dir", spec.Dir},
		{"set-option", "-t", target, "mouse", "on"},
		{"set-option", "-t", target, "status-style", "bg=cyan,fg=black"},
		{"set-option", "-t", target, "status-left", " Shipit · " + title + " · " + ReturnKeys + " returns to Shipit "},
		{"set-option", "-t", target, "status-left-length", "200"},
		{"set-option", "-t", target, "status-right", ""},
		{"set-option", "-w", "-t", target, "window-status-format", ""},
		{"set-option", "-w", "-t", target, "window-status-current-format", ""},
		// Escape reaches the harness at once instead of after 500 ms.
		{"set-option", "-s", "escape-time", "10"},
		// Shift+Left, which xterm-style terminals send as ESC [1;2D
		// and tmux reads as S-Left, detaches without the prefix. The
		// binding is on Shipit's server only; the prefix and d still work.
		{"bind-key", "-n", "S-Left", "detach-client"},
	}
	var args []string
	for i, cmd := range sequence {
		if i > 0 {
			args = append(args, ";")
		}
		for _, arg := range cmd {
			args = append(args, tmuxArg(arg))
		}
	}
	return args
}

// tmuxArg keeps an argument that ends in a semicolon whole: tmux splits a
// command sequence at any argument ending in ";" unless it is escaped as
// "\;", which tmux turns back into ";".
func tmuxArg(arg string) string {
	if rest, ok := strings.CutSuffix(arg, ";"); ok {
		return rest + `\;`
	}
	return arg
}

// listFormat separates fields with |, which no name, time or label holds:
// tmux before 3.4 prints a tab as _. The directory comes last and may.
const listFormat = "#{session_name}|#{pid}|#{session_created}|#{@shipit-project}|#{@shipit-task}|#{@shipit-harness}|#{@shipit-kind}|#{@shipit-phase}|#{@shipit-conversation}|#{@shipit-dispatch-token}|#{@shipit-run}|#{@shipit-dir}"

// List reports the labelled sessions on Shipit's server, newest first.
// Without a server there are none, and no tmux process is started. A socket
// that cannot be connected to counts as no server here: List is what a
// person sees, and concludes nothing durable.
func (t *Tmux) List(ctx context.Context) ([]Session, error) {
	if _, err := os.Lstat(t.socket); err != nil {
		return nil, nil
	}
	sessions, err := t.Sessions(ctx)
	var stopped *tmuxError
	if errors.Is(err, ErrNoServer) || errors.As(err, &stopped) && stopped.noServer() {
		return nil, nil
	}
	return sessions, err
}

// Sessions asks Shipit's server for its labelled sessions, newest first,
// each with the process ID of the server. Unlike List it keeps apart a
// server that answered, a socket no server listens on, which is
// ErrNoServer, and a server that could not be asked, which is any other
// error: tmux missing, a socket that refuses this user, a server that
// does not answer before ctx ends.
func (t *Tmux) Sessions(ctx context.Context) ([]Session, error) {
	if _, err := os.Lstat(t.socket); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoServer
	}
	out, err := t.run(ctx, "list-sessions", "-F", listFormat)
	if err != nil {
		return nil, answer(err)
	}
	var sessions []Session
	for line := range strings.Lines(out) {
		field := strings.SplitN(strings.TrimSuffix(line, "\n"), "|", 12)
		if len(field) != 12 || !strings.HasPrefix(field[0], namePrefix) {
			continue
		}
		server, _ := strconv.Atoi(field[1])
		created, err := strconv.ParseInt(field[2], 10, 64)
		labels := Labels{Project: field[3], Task: field[4], Harness: field[5], Kind: field[6], Phase: field[7], Conversation: field[8], DispatchToken: field[9], Run: field[10]}
		if err != nil || !labels.valid() {
			continue
		}
		sessions = append(sessions, Session{ID: field[0], Labels: labels, Dir: field[11], Started: time.Unix(created, 0), Server: server})
	}
	slices.SortFunc(sessions, newestFirst)
	return sessions, nil
}

// answer reads what tmux said when a command on a session failed: that no
// server listens on the socket is ErrNoServer, that the server has no such
// session is ErrNotFound, and anything else stays what it is, a tmux that
// could not be asked.
func answer(err error) error {
	var said *tmuxError
	switch {
	case !errors.As(err, &said):
		return err
	case said.gone():
		return errors.Join(ErrNoServer, err)
	case strings.Contains(said.stderr, "can't find session"):
		return errors.Join(ErrNotFound, err)
	}
	return err
}

// newestFirst orders sessions by start, newest first, then by name, so the
// later of two sessions started in the same second comes first.
func newestFirst(a, b Session) int {
	if c := b.Started.Compare(a.Started); c != 0 {
		return c
	}
	return strings.Compare(b.ID, a.ID)
}

// Attach shows the session in term until the person detaches with
// Shift+Left or the tmux prefix and d, or the session ends. tmux does not report the harness exit
// status.
func (t *Tmux) Attach(ctx context.Context, id string, term Terminal) (Ending, error) {
	argv, err := t.argv("attach-session", "-t", "="+id)
	if err != nil {
		return Exited, err
	}
	_ = runInTerminal(command(context.Background(), argv, clientEnv(), ""), term)
	if t.has(ctx, id) {
		return Detached, nil
	}
	return Exited, nil
}

// Kill ends the session and its harness. It reports ErrNotFound only when
// the server says it has no such session, and ErrNoServer, which is also an
// ErrNotFound, when no server listens on the socket. Any other error is a
// tmux that could not be asked, and says nothing about the session.
func (t *Tmux) Kill(ctx context.Context, id string) error {
	if _, err := os.Lstat(t.socket); errors.Is(err, fs.ErrNotExist) {
		return ErrNoServer
	}
	if _, err := t.run(ctx, "kill-session", "-t", "="+id); err != nil {
		return answer(err)
	}
	return nil
}

func (t *Tmux) has(ctx context.Context, id string) bool {
	_, err := t.run(ctx, "has-session", "-t", "="+id)
	return err == nil
}

// argv is a tmux client invocation on Shipit's server. -u tells tmux the
// terminal takes UTF-8, as the overview itself assumes, whatever the locale.
func (t *Tmux) argv(args ...string) ([]string, error) {
	path, err := exec.LookPath("tmux")
	if err != nil || !filepath.IsAbs(path) {
		return nil, ErrUnavailable
	}
	return append([]string{path, "-u", "-S", t.socket, "-f", os.DevNull}, args...), nil
}

type tmuxError struct {
	err    error
	stderr string
}

func (e *tmuxError) Error() string { return "tmux: " + e.err.Error() + ": " + e.stderr }
func (e *tmuxError) Unwrap() error { return e.err }

// noServer is a socket this client could not connect to, for any reason.
func (e *tmuxError) noServer() bool {
	return strings.Contains(e.stderr, "no server running") || strings.Contains(e.stderr, "error connecting to")
}

// gone is a socket no server listens on: tmux says "no server running on"
// when the connection is refused, and names the missing file when the
// socket path does not exist. Another connection error, such as a
// permission, is a server that could not be asked.
func (e *tmuxError) gone() bool {
	return strings.Contains(e.stderr, "no server running on") ||
		strings.Contains(e.stderr, "error connecting to") && strings.Contains(e.stderr, "(No such file or directory)")
}

// ServerGone reports evidence that the process pid, a tmux server, runs no
// more: the system has no such process, or keeps only the entry of one
// that exited and was not collected yet, which Linux shows as state Z.
// Without that evidence, and for an unknown pid, it reports false.
func ServerGone(pid int) bool {
	if pid <= 0 {
		return false
	}
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	// The state follows the command name, which is in parentheses.
	stat, _ := os.ReadFile(filepath.Clean(filepath.Join("/proc", strconv.Itoa(pid), "stat")))
	after := bytes.LastIndex(stat, []byte(") "))
	return after >= 0 && len(stat) > after+2 && stat[after+2] == 'Z'
}

func (t *Tmux) run(ctx context.Context, args ...string) (string, error) {
	argv, err := t.argv(args...)
	if err != nil {
		return "", err
	}
	cmd := command(ctx, argv, clientEnv(), "")
	// A client that ctx ended is killed; what it started may still hold
	// its output open, which Run then stops waiting for.
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", &tmuxError{err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return stdout.String(), nil
}

// inheritedOverrides are the only SHIPIT_ variables that leave the process
// that holds them: the directory overrides, which a shipit command run
// inside a session needs to reach the same daemon and harness stores.
var inheritedOverrides = []string{"SHIPIT_CONFIG_DIR", "SHIPIT_DATA_DIR", "SHIPIT_RUNTIME_DIR", "SHIPIT_CLAUDE_CONFIG_DIR", "SHIPIT_CODEX_HOME"}

// Inherited reports whether a variable of the process that starts a
// session, or Shipit's tmux server, may reach them. Shipit reads its own
// settings and secrets from SHIPIT_ variables, such as a run-scoped
// SHIPIT_FLOW_CREDENTIAL and a released-build token SHIPIT_BUILD_TOKEN_*:
// none of them is inherited but the directory overrides.
func Inherited(name string) bool {
	return !strings.HasPrefix(name, "SHIPIT_") || slices.Contains(inheritedOverrides, name)
}

// Environment is env without the variables that are not Inherited. It is
// the one rule for the environment of a session the daemon starts for a
// dispatch and for the tmux client, whose environment the server it starts
// keeps as the global environment of every pane.
func Environment(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return !Inherited(name)
	})
}

// clientEnv is this environment without the person's tmux session, so tmux
// neither refuses to nest nor connects to their server, and without what
// is not Inherited, so the server a client starts never holds it.
func clientEnv() []string {
	return slices.DeleteFunc(Environment(os.Environ()), func(kv string) bool {
		return strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=")
	})
}

// clean removes from a running server's global environment the variables
// that are not Inherited. A server started by an earlier Shipit, or by a
// client that held them, keeps them for as long as it has sessions; this
// keeps them from the panes started from now on. Without a server there is
// nothing to do, and a server that cannot be asked is left as it is.
func (t *Tmux) clean(ctx context.Context) {
	if _, err := os.Lstat(t.socket); err != nil {
		return
	}
	out, _ := t.run(ctx, "show-environment", "-g")
	for line := range strings.Lines(out) {
		if name, _, set := strings.Cut(strings.TrimSuffix(line, "\n"), "="); set && !Inherited(name) {
			_, _ = t.run(ctx, "set-environment", "-g", "-u", name)
		}
	}
}

// launchSpec is the launch file: what the launcher runs.
type launchSpec struct {
	Dir       string   `json:"dir"`
	Argv      []string `json:"argv"`
	Env       []string `json:"env"`
	StatusDir string   `json:"status_dir,omitempty"`
}

// paneVariables come from the tmux pane, not the launch file.
var paneVariables = []string{"TERM", "TMUX", "TMUX_PANE"}

// Launch runs the session process a launch file describes in term, the
// tmux pane the launcher runs in, and waits for it. It removes the file
// first, so the prompt and environment stay on disk only until the session
// starts. The process keeps the pane's TERM, TMUX and TMUX_PANE.
func Launch(path string, term Terminal) error {
	dir, name := filepath.Split(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ErrSpec
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(name)
	_ = root.Remove(name)
	var spec launchSpec
	if err != nil || json.Unmarshal(data, &spec) != nil || !filepath.IsAbs(spec.Dir) || len(spec.Argv) == 0 || !filepath.IsAbs(spec.Argv[0]) {
		return ErrSpec
	}
	env := slices.DeleteFunc(spec.Env, func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return slices.Contains(paneVariables, key)
	})
	for _, key := range paneVariables {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	cmd := command(context.Background(), spec.Argv, env, spec.Dir)
	if spec.StatusDir != "" {
		return runManagedTerminal(cmd, term, spec.StatusDir)
	}
	return runInTerminal(cmd, term)
}

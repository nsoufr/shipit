package sessionhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
// @shipit-dispatch-token, @shipit-run and @shipit-dir), so List rebuilds
// them from tmux alone. Older sessions may have no phase label. A project
// session also has @shipit-scope, which distinguishes it from a session
// missing its task label.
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
	names, err := t.sessionListing(ctx, "#{session_name}")
	if err != nil {
		return Session{}, err
	}
	subject := spec.Labels.Task
	if subject == "" {
		subject = "session"
	}
	base := namePrefix + subject[:min(8, len(subject))] + "-" + spec.Labels.Harness + "-"
	occupied := make(map[string]bool)
	for name := range strings.Lines(names) {
		occupied[strings.TrimSuffix(name, "\n")] = true
	}
	name := base + "1"
	for n := 2; occupied[name]; n++ {
		name = base + strconv.Itoa(n)
	}
	if spec.Labels.Run != "" {
		name = namePrefix + spec.Labels.Run
	}
	// The spec holds only strings, so it always encodes.
	data, _ := json.Marshal(launchSpec{Dir: spec.Dir, Argv: spec.Argv, Env: spec.Env, StatusDir: spec.StatusDir})
	if err := os.MkdirAll(t.specs, 0o700); err != nil {
		return Session{}, err
	}
	// Two launchers can choose the same tmux name before either starts.
	// Keep their payloads independent so a failed start removes only its own.
	file, err := os.CreateTemp(t.specs, "launch-*.json")
	if err != nil {
		return Session{}, err
	}
	launch := file.Name()
	_, err = file.Write(data)
	err = errors.Join(err, file.Close())
	if err == nil {
		_, err = t.run(ctx, startArgs(name, spec, append(slices.Clone(t.launcher), launch))...)
	}
	if err != nil {
		_ = os.Remove(launch)
		return Session{}, err
	}
	return Session{ID: name, Labels: spec.Labels, Dir: spec.Dir, Started: time.Now().Truncate(time.Second)}, nil
}

// startArgs creates the detached session and configures it in one tmux
// command sequence, so the session is ready to attach when Start returns.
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
		append([]string{"new-session", "-d", "-s", name}, command...),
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
	if spec.Labels.Task == "" {
		sequence = append(sequence, []string{"set-option", "-t", target, "@shipit-scope", "project"})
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
const listFormat = "#{session_name}|#{session_created}|#{@shipit-project}|#{@shipit-task}|#{@shipit-harness}|#{@shipit-kind}|#{@shipit-phase}|#{@shipit-conversation}|#{@shipit-dispatch-token}|#{@shipit-run}|#{@shipit-scope}|#{@shipit-dir}"

// List reports the labelled sessions on Shipit's server, newest first.
// Without a server there are none, and no tmux process is started.
func (t *Tmux) List(ctx context.Context) ([]Session, error) {
	out, err := t.sessionListing(ctx, listFormat)
	if err != nil {
		return nil, err
	}
	var sessions []Session
	for line := range strings.Lines(out) {
		field := strings.SplitN(strings.TrimSuffix(line, "\n"), "|", 12)
		if len(field) != 12 || !strings.HasPrefix(field[0], namePrefix) {
			continue
		}
		created, err := strconv.ParseInt(field[1], 10, 64)
		labels := Labels{Project: field[2], Task: field[3], Harness: field[4], Kind: field[5], Phase: field[6], Conversation: field[7], DispatchToken: field[8], Run: field[9]}
		if err != nil || !labels.valid() || labels.Task == "" && field[10] != "project" {
			continue
		}
		sessions = append(sessions, Session{ID: field[0], Labels: labels, Dir: field[11], Started: time.Unix(created, 0)})
	}
	slices.SortFunc(sessions, newestFirst)
	return sessions, nil
}

func (t *Tmux) sessionListing(ctx context.Context, format string) (string, error) {
	if _, err := os.Lstat(t.socket); err != nil {
		return "", nil
	}
	out, err := t.run(ctx, "list-sessions", "-F", format)
	var stopped *tmuxError
	if errors.As(err, &stopped) && stopped.noServer() {
		return "", nil
	}
	return out, err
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

// Kill ends the session and its harness.
func (t *Tmux) Kill(ctx context.Context, id string) error {
	if !t.has(ctx, id) {
		return ErrNotFound
	}
	_, err := t.run(ctx, "kill-session", "-t", "="+id)
	return err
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

// noServer is a socket that no tmux server listens on.
func (e *tmuxError) noServer() bool {
	return strings.Contains(e.stderr, "no server running") || strings.Contains(e.stderr, "error connecting to")
}

func (t *Tmux) run(ctx context.Context, args ...string) (string, error) {
	argv, err := t.argv(args...)
	if err != nil {
		return "", err
	}
	cmd := command(ctx, argv, clientEnv(), "")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", &tmuxError{err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return stdout.String(), nil
}

// clientEnv is this environment without the person's tmux session, so tmux
// neither refuses to nest nor connects to their server.
func clientEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=")
	})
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

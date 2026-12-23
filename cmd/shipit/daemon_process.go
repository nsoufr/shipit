package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/daemon"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const daemonHelp = `Usage: shipit [global options] daemon [ps | kill [--force]]

Without a subcommand, run the daemon in the foreground until it is interrupted.
Bare shipit and shipit init on a terminal start the daemon from that shell
when none is running, detached from the terminal and with the shell's
environment.

  ps             Show the daemon that answers for the runtime directory
  kill           Ask that daemon to shut down and wait until it is gone
  kill --force   Stop it while daemon runs are in progress; they are
                 interrupted and the next daemon reconciles them at startup
`

const healthHelp = "Usage: shipit [global options] health\n"

var (
	// daemonStopWait bounds the wait for a stopping daemon to be gone.
	daemonStopWait = 60 * time.Second
	// daemonStartWait bounds the wait for a daemon started from the shell.
	daemonStartWait = 30 * time.Second
)

const (
	// A detached daemon exits with this status when another daemon holds the
	// runtime directory, so the shell that started it waits for that one.
	daemonRuntimeBusyExit = 75
	// daemonStartAttempts bounds how often one command starts a daemon that
	// finds the runtime or the database taken although the runtime lock is
	// free again.
	daemonStartAttempts = 3
	// daemonPoll is the pause between two looks at a daemon that is
	// starting or shutting down.
	daemonPoll = 25 * time.Millisecond
)

var daemonRuntimeBusy = problem{"daemon_in_use", "The runtime directory or database is already in use.", daemonRuntimeBusyExit}

// daemonTransition reports a runtime directory whose lock a daemon holds
// while nothing answers on its socket.
func daemonTransition(runtimeDir string) problem {
	return problem{"daemon_transition", "A Shipit daemon holds " + runtimeDir + " and does not answer: it is starting or shutting down. Try again in a moment.", 7}
}

// daemonProcess is the result of shipit daemon ps.
type daemonProcess struct {
	Status string `json:"status"`
	daemon.Process
}

// daemonKill is the result of shipit daemon kill.
type daemonKill struct {
	Status          string `json:"status"`
	RuntimeDir      string `json:"runtime_dir"`
	PID             int    `json:"pid,omitempty"`
	InterruptedRuns int    `json:"interrupted_runs,omitempty"`
	// Waited marks a kill that found a daemon starting or shutting down
	// and waited until it had released the runtime directory.
	Waited bool `json:"waited,omitempty"`
}

// daemonRefusal carries the runs that keep a daemon from stopping.
type daemonRefusal []daemon.ActiveRun

func daemonCommand(ctx context.Context, opts globalOptions, name string, args []string) (any, error) {
	if name == "daemon" && len(args) != 0 && (args[0] == "ps" || args[0] == "kill") {
		return daemonControl(ctx, opts, args[0], args[1:])
	}
	help := healthHelp
	var detached bool
	f := newFlags()
	if name == "daemon" {
		help = daemonHelp
		// Internal: bare shipit passes it to the daemon it starts.
		f.boolean("detached", &detached)
	}
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return helpText(help), nil
	} else if err != nil || f.NArg() != 0 || len(args) != 0 && args[0] == "--" {
		return nil, argumentError
	}
	_, settings, err := opts.settings()
	if err != nil {
		return nil, err
	}
	if name == "health" {
		return (daemon.Client{RuntimeDir: settings.RuntimeDir}).Health(ctx)
	}
	if os.Getenv(daemon.FlowLeaseEnv) != "" {
		// A daemon never carries a run credential into the sessions it
		// starts. Removing the variable inside this process would leave it
		// in the environment the system shows for the daemon, so the same
		// command replaces itself, with everything else unchanged.
		executable, err := os.Executable()
		if err == nil {
			err = replaceProcess(executable, os.Args, environmentWithoutRunCredential())
		}
		return nil, err
	}
	settings.Start = daemon.Start{Version: version, Automatic: detached}
	settings.Start.Executable, _ = os.Executable()
	settings.Start.WorkingDir, _ = os.Getwd()
	if detached {
		settings.Start.LogFile = daemon.LogFile(settings.DataDir)
		// Only the automatic start may claim that log: run by hand, the
		// flag would report a file this process does not write.
		if !detachedHandOff(settings.Start.LogFile) {
			return nil, argumentError
		}
	}
	err = daemon.Run(ctx, settings)
	if detached && errors.Is(err, daemon.ErrSocketInUse) {
		return nil, daemonRuntimeBusy
	}
	return daemonStatus{Status: "stopped"}, err
}

func daemonControl(ctx context.Context, opts globalOptions, action string, args []string) (any, error) {
	var force bool
	f := newFlags()
	if action == "kill" {
		f.boolean("force", &force)
	}
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return helpText(daemonHelp), nil
	} else if err != nil || f.NArg() != 0 {
		return nil, argumentError
	}
	_, runtimeDir, err := opts.directories()
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: runtimeDir}
	if action == "ps" {
		process, err := client.Process(ctx)
		if daemonAbsent(err) {
			// Only a free runtime lock means that there is no daemon.
			held, lockErr := client.RuntimeHeld()
			switch {
			case lockErr != nil:
				return nil, lockErr
			case held:
				return nil, daemonTransition(runtimeDir)
			}
			return nil, problem{"unavailable", "No Shipit daemon is running for " + runtimeDir + ". Run shipit in a terminal to start it.", 3}
		}
		return daemonProcess{"running", process}, err
	}
	receipt, waited, err := stopDaemon(ctx, client, force)
	switch {
	case daemonAbsent(err):
		return daemonKill{Status: "not_running", RuntimeDir: runtimeDir, Waited: waited}, nil
	case errors.Is(err, errRuntimeHeld):
		return nil, problem{"daemon_stop_pending", "A Shipit daemon still holds " + runtimeDir + " and does not answer: it is starting or shutting down. Check shipit daemon ps before starting another.", 7}
	case errors.Is(err, daemon.ErrStopPending):
		return nil, problem{"daemon_stop_pending", fmt.Sprintf("The Shipit daemon (PID %d) accepted the stop and has not exited yet. Check shipit daemon ps before starting another.", receipt.PID), 7}
	case err != nil:
		return nil, err
	case !receipt.Stopping:
		return daemonRefusal(receipt.Runs), problem{"daemon_busy", fmt.Sprintf("The Shipit daemon (PID %d) has %s in progress: %s. Let %s finish, or rerun with --force to interrupt %s.",
			receipt.PID, countRuns(receipt.ActiveRuns), listRuns(receipt.Runs, receipt.ActiveRuns), pronoun(receipt.ActiveRuns), pronoun(receipt.ActiveRuns)), 6}
	}
	return daemonKill{Status: "stopped", RuntimeDir: runtimeDir, PID: receipt.PID, InterruptedRuns: receipt.ActiveRuns}, nil
}

// errRuntimeHeld ends the wait of a kill for a daemon that neither answers
// nor releases the runtime lock.
var errRuntimeHeld = errors.New("the runtime lock is held and no daemon answers")

// stopDaemon sends the stop to the daemon that answers. While nothing
// answers and the runtime lock is held, a daemon is starting or shutting
// down: stopDaemon asks again, within the same wait, until one answers or the
// lock is free, and reports whether it waited. Only a free lock leaves the
// error of an absent daemon.
func stopDaemon(ctx context.Context, client daemon.Client, force bool) (daemon.StopReceipt, bool, error) {
	deadline := time.Now().Add(daemonStopWait)
	waited := false
	for {
		receipt, err := client.Stop(ctx, force, time.Until(deadline))
		if !daemonAbsent(err) {
			return receipt, waited, err
		}
		held, lockErr := client.RuntimeHeld()
		switch {
		case lockErr != nil:
			return receipt, waited, lockErr
		case !held:
			return receipt, waited, err
		case !time.Now().Before(deadline):
			return receipt, waited, errRuntimeHeld
		}
		waited = true
		// An interrupt ends the pause, and the next stop returns it.
		select {
		case <-ctx.Done():
		case <-time.After(daemonPoll):
		}
	}
}

// replaceProcess replaces this process with executable, keeping its PID,
// descriptors and terminal.
var replaceProcess = syscall.Exec

// environmentWithoutRunCredential is this process's environment without the
// run-scoped flow credential of an agent session. A daemon gets everything
// else unchanged.
func environmentWithoutRunCredential() []string {
	return slices.DeleteFunc(os.Environ(), func(variable string) bool {
		return strings.HasPrefix(variable, daemon.FlowLeaseEnv+"=")
	})
}

// detachedHandOff reports whether this process is the daemon the automatic
// start runs: it leads its own session and writes its output to logFile.
func detachedHandOff(logFile string) bool {
	log, err := os.Stat(logFile)
	if err != nil {
		return false
	}
	for _, output := range []*os.File{os.Stdout, os.Stderr} {
		if info, err := output.Stat(); err != nil || !os.SameFile(log, info) {
			return false
		}
	}
	session, err := unix.Getsid(0)
	return err == nil && session == os.Getpid()
}

// terminalText shows a value the daemon supplied. Text that a terminal shows
// as it is stays; anything else is quoted with its control and formatting
// characters escaped, so that it cannot forge lines.
func terminalText(text string) string {
	if utf8.ValidString(text) && strings.IndexFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 {
		return text
	}
	return strconv.Quote(text)
}

// daemonAbsent reports that no process listens on the runtime socket: the
// socket is missing or refuses connections. A daemon that is starting or
// shutting down looks the same; Client.RuntimeHeld tells them apart.
func daemonAbsent(err error) bool {
	return err == daemon.ErrUnavailable || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

func countRuns(n int) string {
	if n == 1 {
		return "1 run"
	}
	return fmt.Sprintf("%d runs", n)
}

func pronoun(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

func describeRun(run daemon.ActiveRun) string {
	line := terminalText(string(run.Phase))
	if run.TaskID != "" {
		line += " · task " + terminalText(string(run.TaskID))
	}
	return line + " · run " + terminalText(string(run.RunID))
}

func listRuns(runs []daemon.ActiveRun, total int) string {
	names := make([]string, 0, len(runs)+1)
	for _, run := range runs {
		names = append(names, describeRun(run))
	}
	if total > len(runs) {
		names = append(names, fmt.Sprintf("and %d more", total-len(runs)))
	}
	return strings.Join(names, "; ")
}

func formatDaemonProcess(p daemonProcess) string {
	var out strings.Builder
	how, log := "in the foreground", "none: its output goes to its own terminal"
	if p.Start == daemon.StartAutomatic {
		how, log = "automatically from a shell", p.LogFile
	}
	fmt.Fprintf(&out, "Shipit daemon is running (PID %d)\n", p.PID)
	fmt.Fprintf(&out, "  Started      %s, %s\n", p.StartedAt.Format(time.RFC3339), how)
	for _, row := range [][2]string{{"Version", p.Version}, {"Executable", p.Executable}, {"Started in", p.WorkingDir},
		{"Config", p.ConfigDir}, {"Data", p.DataDir}, {"Runtime", p.RuntimeDir}, {"Log", log}} {
		fmt.Fprintf(&out, "  %-12s %s\n", row[0], terminalText(row[1]))
	}
	if p.ActiveRuns == 0 {
		fmt.Fprint(&out, "  Daemon runs  none in progress\n")
		return out.String()
	}
	sessions := "sessions"
	if p.ManagedSessions == 1 {
		sessions = "session"
	}
	fmt.Fprintf(&out, "  Daemon runs  %d in progress, %d managed %s\n", p.ActiveRuns, p.ManagedSessions, sessions)
	for _, run := range p.Runs {
		line := describeRun(run)
		if run.ManagedSession {
			line += " · managed session"
		}
		fmt.Fprintf(&out, "    %s\n", line)
	}
	if hidden := p.ActiveRuns - len(p.Runs); hidden > 0 {
		fmt.Fprintf(&out, "    and %d more\n", hidden)
	}
	return out.String()
}

func formatDaemonKill(k daemonKill) string {
	switch {
	case k.Status == "not_running" && k.Waited:
		return "No Shipit daemon is running for " + k.RuntimeDir + ". One that was starting or shutting down has released the runtime directory.\n"
	case k.Status == "not_running":
		return "No Shipit daemon is running for " + k.RuntimeDir + ".\n"
	case k.InterruptedRuns == 0:
		return fmt.Sprintf("Stopped the Shipit daemon (PID %d).\n", k.PID)
	case k.InterruptedRuns == 1:
		return fmt.Sprintf("Stopped the Shipit daemon (PID %d). 1 daemon run was interrupted; the next daemon reconciles it when it starts.\n", k.PID)
	}
	return fmt.Sprintf("Stopped the Shipit daemon (PID %d). %d daemon runs were interrupted; the next daemon reconciles them when it starts.\n", k.PID, k.InterruptedRuns)
}

// interactiveTerminal reports whether a person is at the terminal of this
// command, and returns its output: standard output is a terminal, and
// standard input is a terminal with a known size whose foreground process
// group is this command's. Bare shipit and shipit init start a daemon only
// then.
func interactiveTerminal(stdout io.Writer) (*os.File, bool) {
	output, file := stdout.(*os.File)
	if !file || !term.IsTerminal(int(output.Fd())) {
		return nil, false
	}
	_, err := foregroundSize(int(os.Stdin.Fd()))
	return output, err == nil
}

// ensureDaemon starts the daemon from this shell when none listens on the
// runtime socket. Any other state is left for the caller to report. The one
// line about the wait goes to a terminal on standard error and nowhere else.
func ensureDaemon(ctx context.Context, client daemon.Client, cfg daemon.Config) error {
	if _, err := client.Health(ctx); !daemonAbsent(err) {
		return nil
	}
	var notice io.Writer = io.Discard
	if term.IsTerminal(int(os.Stderr.Fd())) {
		notice = os.Stderr
	}
	executable, _ := os.Executable()
	return startDaemon(ctx, client, executable, cfg, notice)
}

// descriptorDir lists this process's open descriptors on Linux and macOS.
var descriptorDir = "/dev/fd"

// closeOnExec marks every descriptor above standard error that dir lists
// for this process, so that a process it starts inherits none of them.
func closeOnExec(dir string) error {
	entries, err := os.ReadDir(dir)
	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil && fd > 2 {
			unix.CloseOnExec(fd)
		}
	}
	return err
}

// startDaemon runs executable as a daemon for cfg's directories, detached
// from the terminal, and waits until a daemon is ready. The daemon gets its
// own session, the null device as input, the private log as output and no
// other descriptor of this process. It inherits this process's working
// directory and its environment without the run-scoped flow credential.
//
// The runtime lock decides what the wait means. While another process holds
// it and nothing answers, a daemon is starting or shutting down, and nothing
// is started against it. Once the lock is free and nothing answers,
// startDaemon starts the daemon, again if the one it started lost the
// runtime to a daemon that has since gone.
func startDaemon(ctx context.Context, client daemon.Client, executable string, cfg daemon.Config, notice io.Writer) error {
	log, logPath, err := daemon.OpenLog(cfg)
	if err != nil {
		return err
	}
	defer log.Close()
	// The shell may have left descriptors open, as in shipit 3>file.
	if err := closeOnExec(descriptorDir); err != nil {
		return err
	}
	// Keep the path components that configuration resolution selected.
	configDir := strings.TrimSuffix(cfg.ConfigFile, "/config.json")
	if configDir == "" {
		configDir = "/"
	}
	fmt.Fprintf(notice, "Starting the Shipit daemon. Its log is %s.\n", logPath)
	notReady := problem{"daemon_start", "The Shipit daemon did not become ready. See " + logPath + ".", 3}
	tick := time.NewTicker(daemonPoll)
	defer tick.Stop()
	limit := time.NewTimer(daemonStartWait)
	defer limit.Stop()
	ready := func() bool {
		_, err := client.Health(ctx)
		return err == nil
	}
	// A lock that cannot be read is the started daemon's to report.
	held := func() bool {
		held, err := client.RuntimeHeld()
		return err == nil && held
	}
	state := awaitDaemon(ctx, ready, held, nil, tick.C, limit.C)
	for starts := 0; state == daemonMissing && starts < daemonStartAttempts; starts++ {
		// #nosec G204 -- Re-exec this command's own executable with the fixed daemon subcommand and its resolved directories as separate operands, without a shell.
		cmd := exec.Command(executable, "--config-dir", configDir, "--data-dir", cfg.DataDir, "--runtime-dir", cfg.RuntimeDir, "daemon", "--detached")
		cmd.Stdout, cmd.Stderr = log, log
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Env = environmentWithoutRunCredential()
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(log, "shipit: could not start the daemon: %v\n", err)
			return notReady
		}
		exited := make(chan int, 1)
		go func() {
			_ = cmd.Wait()
			exited <- cmd.ProcessState.ExitCode()
		}()
		state = awaitDaemon(ctx, ready, held, exited, tick.C, limit.C)
	}
	switch {
	case state == daemonReady:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return notReady
}

// What a wait for the daemon found.
const (
	// daemonReady: a daemon answers.
	daemonReady = iota
	// daemonMissing: nothing answers and the runtime lock is free.
	daemonMissing
	// daemonNotReady: the started process failed, or the wait ended.
	daemonNotReady
)

// awaitDaemon polls ready on every tick until a daemon answers. exited
// carries the exit status of the process this command started, and is nil
// when it started none. While that process runs, only ready is asked. Once it
// has exited because another daemon had the runtime, or when none was
// started, held says whether a daemon still owns the runtime: a free lock
// with no answer ends the wait as daemonMissing, so that the caller starts
// one. A started process that fails otherwise, an interrupt and the limit
// end it as daemonNotReady.
func awaitDaemon(ctx context.Context, ready, held func() bool, exited <-chan int, tick, limit <-chan time.Time) int {
	for {
		switch {
		case ready():
			return daemonReady
		case exited == nil && !held():
			return daemonMissing
		}
		select {
		case <-ctx.Done():
			return daemonNotReady
		case code := <-exited:
			if code != daemonRuntimeBusyExit {
				return daemonNotReady
			}
			exited = nil
		case <-limit:
			return daemonNotReady
		case <-tick:
		}
	}
}

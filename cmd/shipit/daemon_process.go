package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
)

const daemonHelp = `Usage: shipit [global options] daemon [ps | kill [--force]]

Without a subcommand, run the daemon in the foreground until it is interrupted.
Bare shipit on a terminal starts the daemon from that shell when none is
running, detached from the terminal and with the shell's environment.

  ps             Show the daemon that answers for the runtime directory
  kill           Ask that daemon to shut down and wait until it is gone
  kill --force   Stop it while daemon runs are in progress; they are
                 interrupted and the next daemon reconciles them at startup
`

const healthHelp = "Usage: shipit [global options] health\n"

// daemonStopWait bounds the wait for a stopping daemon to be gone.
var daemonStopWait = 60 * time.Second

const (
	// daemonStartWait bounds the wait for a daemon started from the shell.
	daemonStartWait = 30 * time.Second
	// A detached daemon exits with this status when another daemon holds the
	// runtime directory, so the shell that started it waits for that one.
	daemonRuntimeBusyExit = 75
)

var (
	daemonAgentStart  = problem{"daemon_autostart_refused", "The Shipit daemon is not running, and an agent session may not start it. Run shipit in your own terminal.", 4}
	daemonRuntimeBusy = problem{"daemon_in_use", "The runtime directory or database is already in use.", daemonRuntimeBusyExit}
)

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
	settings.Start = daemon.Start{Version: version, Automatic: detached}
	settings.Start.Executable, _ = os.Executable()
	settings.Start.WorkingDir, _ = os.Getwd()
	if detached {
		settings.Start.LogFile = daemon.LogFile(settings.DataDir)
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
			return nil, problem{"unavailable", "No Shipit daemon is running for " + runtimeDir + ". Run shipit in a terminal to start it.", 3}
		}
		return daemonProcess{"running", process}, err
	}
	receipt, err := client.Stop(ctx, force, daemonStopWait)
	switch {
	case daemonAbsent(err):
		return daemonKill{Status: "not_running", RuntimeDir: runtimeDir}, nil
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

// daemonAbsent reports that no process listens on the runtime socket: the
// socket is missing or refuses connections.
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
	line := string(run.Phase)
	if run.TaskID != "" {
		line += " · task " + string(run.TaskID)
	}
	return line + " · run " + string(run.RunID)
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
		fmt.Fprintf(&out, "  %-12s %s\n", row[0], row[1])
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
	case k.Status == "not_running":
		return "No Shipit daemon is running for " + k.RuntimeDir + ".\n"
	case k.InterruptedRuns == 0:
		return fmt.Sprintf("Stopped the Shipit daemon (PID %d).\n", k.PID)
	case k.InterruptedRuns == 1:
		return fmt.Sprintf("Stopped the Shipit daemon (PID %d). 1 daemon run was interrupted; the next daemon reconciles it when it starts.\n", k.PID)
	}
	return fmt.Sprintf("Stopped the Shipit daemon (PID %d). %d daemon runs were interrupted; the next daemon reconciles them when it starts.\n", k.PID, k.InterruptedRuns)
}

// ensureDaemon starts the daemon from this shell when none listens on the
// runtime socket. Any other state is left for the overview to report.
func (session overviewSession) ensureDaemon(ctx context.Context) error {
	if _, err := session.client.Health(ctx); !daemonAbsent(err) {
		return nil
	}
	// An agent session's environment must never become the daemon's.
	if os.Getenv(daemon.FlowLeaseEnv) != "" {
		return daemonAgentStart
	}
	executable, _ := os.Executable()
	return startDaemon(ctx, session.client, executable,
		daemon.Config{DataDir: session.dataDir, RuntimeDir: session.runtime, ConfigFile: session.configFile})
}

// startDaemon runs executable as a daemon for cfg's directories, detached
// from the terminal, and waits until it is ready. The daemon gets its own
// session, the null device as input and the private log as output, and
// inherits this process's environment and working directory unchanged. When
// another shell's daemon wins the runtime directory, that one is awaited.
func startDaemon(ctx context.Context, client daemon.Client, executable string, cfg daemon.Config) error {
	log, logPath, err := daemon.OpenLog(cfg)
	if err != nil {
		return err
	}
	defer log.Close()
	// Keep the path components that configuration resolution selected.
	configDir := strings.TrimSuffix(cfg.ConfigFile, "/config.json")
	if configDir == "" {
		configDir = "/"
	}
	// #nosec G204 -- Re-exec this command's own executable with the fixed daemon subcommand and its resolved directories as separate operands, without a shell.
	cmd := exec.Command(executable, "--config-dir", configDir, "--data-dir", cfg.DataDir, "--runtime-dir", cfg.RuntimeDir, "daemon", "--detached")
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	notReady := problem{"daemon_start", "The Shipit daemon did not become ready. See " + logPath + ".", 3}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(log, "shipit: could not start the daemon: %v\n", err)
		return notReady
	}
	exited := make(chan int, 1)
	go func() {
		_ = cmd.Wait()
		exited <- cmd.ProcessState.ExitCode()
	}()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	limit := time.NewTimer(daemonStartWait)
	defer limit.Stop()
	ready := func() bool {
		_, err := client.Health(ctx)
		return err == nil
	}
	switch {
	case awaitDaemon(ctx, ready, exited, tick.C, limit.C):
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	}
	return notReady
}

// awaitDaemon polls ready on every tick until it holds. It gives up when the
// started process exits, unless that process found the runtime directory
// held by another daemon, and at the limit.
func awaitDaemon(ctx context.Context, ready func() bool, exited <-chan int, tick, limit <-chan time.Time) bool {
	for {
		if ready() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case code := <-exited:
			if code != daemonRuntimeBusyExit {
				return false
			}
			exited = nil
		case <-limit:
			return false
		case <-tick:
		}
	}
}

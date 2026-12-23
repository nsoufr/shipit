package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/service"
)

func main() {
	if len(os.Args) >= 3 && os.Args[1] == daemon.PhaseScriptHelper {
		os.Exit(daemon.RunPhaseScriptHelper(os.Args[2], os.Args[3:]...))
	}
	// Keep stdio EPIPE and cancellation handling active until process exit,
	// including when a write is still blocked after an interrupt.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

const shutdownOutputGrace = 250 * time.Millisecond

type globalOptions struct {
	json       bool
	version    bool
	configDir  string
	dataDir    string
	runtimeDir string
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runForHost(ctx, args, stdout, stderr, localServiceHost(runtime.GOOS))
}

func runForHost(ctx context.Context, args []string, stdout, stderr io.Writer, host serviceHost) int {
	var opts globalOptions
	value, err := command(ctx, &opts, args, host)
	if login, ok := value.(todoistLogin); ok {
		value, err = login.run(ctx, stderr)
	}
	if upgrading, ok := value.(upgradeRun); ok {
		value, err = upgrading.run(ctx, stderr)
	}
	if launch, ok := value.(sessionLaunch); ok {
		return launch.run(stderr)
	}
	if start, ok := value.(projectSessionStart); ok {
		value, err = start.run(ctx, stderr)
		if err == nil && !opts.json {
			return 0
		}
	}
	if session, ok := value.(overviewSession); ok {
		err = session.run(ctx, stdout)
		if err == nil {
			return 0
		}
	}
	if stream, ok := value.(artifactStdout); ok {
		err = writeOutput(ctx, 0, func() error { return stream(stdout) })
		if err == nil {
			return 0
		}
	}
	if err == nil {
		var grace time.Duration
		if _, stopped := value.(daemonStatus); stopped {
			grace = shutdownOutputGrace
		}
		if writeOutput(ctx, grace, func() error { return writeResult(stdout, value, opts.json) }) == nil {
			return 0
		}
		err = outputError
		if _, exported := value.(exportedArtifact); exported {
			err = exportPublishedError
		}
	}
	problem := diagnose(err)
	if result, ok := value.(initResult); ok {
		_ = writeOutput(ctx, shutdownOutputGrace, func() error { return writeInitProblem(stderr, problem, opts.json, result) })
		return problem.exit
	}
	if result, ok := value.(skillsSyncResult); ok {
		_ = writeOutput(ctx, shutdownOutputGrace, func() error { return writeSkillsSyncProblem(stderr, problem, opts.json, result) })
		return problem.exit
	}
	var detail *service.Result
	if result, ok := value.(service.Result); ok {
		detail = &result
	}
	_ = writeOutput(ctx, shutdownOutputGrace, func() error { return writeProblem(stderr, problem, opts.json, detail) })
	return problem.exit
}

func command(ctx context.Context, opts *globalOptions, args []string, host serviceHost) (any, error) {
	root := newFlags()
	root.boolean("json", &opts.json)
	root.boolean("version", &opts.version)
	root.text("config-dir", &opts.configDir)
	root.text("data-dir", &opts.dataDir)
	root.text("runtime-dir", &opts.runtimeDir)
	err := root.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(rootHelp), nil
	case err != nil:
		return nil, argumentError
	case root.emptyValue("config-dir", opts.configDir), root.emptyValue("data-dir", opts.dataDir),
		root.emptyValue("runtime-dir", opts.runtimeDir):
		return nil, argumentError
	case opts.version && root.NArg() == 0:
		return versionInfo{Version: version}, nil
	case opts.version:
		return nil, argumentError
	case root.NArg() == 0:
		return overviewCommand(ctx, *opts)
	}

	commandName, rest := root.Arg(0), root.Args()[1:]
	switch commandName {
	case "help", "version":
		if len(rest) != 0 {
			return nil, argumentError
		}
		if commandName == "version" {
			return versionInfo{Version: version}, nil
		}
		return helpText(rootHelp), nil
	case sessionLauncher:
		// Internal: tmux runs it for each background session.
		if len(rest) != 1 {
			return nil, argumentError
		}
		return sessionLaunch(rest[0]), nil
	case "init":
		return initCommand(ctx, *opts, host, rest)
	case "flow":
		return flowCommand(ctx, *opts, rest)
	case "skills":
		return skillsCommand(ctx, *opts, rest)
	case "daemon", "health":
		return daemonCommand(ctx, *opts, host.platform, commandName, rest)
	case "service":
		return serviceCommand(ctx, *opts, host, rest)
	case "metrics":
		return metricsCommand(ctx, *opts, rest)
	case "report":
		return reportCommand(ctx, *opts, rest)
	case "todoist":
		return todoistAuthCommand(ctx, *opts, host.platform, rest)
	case "tad":
		return tadCommand(ctx, *opts, rest)
	case "task":
		if len(rest) != 0 && (rest[0] == "report" || rest[0] == "move") {
			return cardCommand(ctx, *opts, rest[0], rest[1:])
		}
		if len(rest) != 0 && (rest[0] == "comment" || rest[0] == "artifact") {
			return evidenceCommand(ctx, *opts, rest[0], rest[1:])
		}
		if len(rest) != 0 && workflowGroups[rest[0]] != "" {
			return workflowCommand(ctx, *opts, rest[0], rest[1:])
		}
		return trackingCommand(ctx, *opts, commandName, rest)
	case "project":
		if len(rest) != 0 && rest[0] == "execution" {
			return executionCommand(ctx, *opts, rest[1:])
		}
		return trackingCommand(ctx, *opts, commandName, rest)
	case "inbox":
		return inboxCommand(ctx, *opts, rest)
	case "session":
		return sessionCommand(ctx, *opts, rest)
	case "upgrade":
		return upgradeCommand(ctx, *opts, rest)
	default:
		return nil, argumentError
	}
}

func daemonCommand(ctx context.Context, opts globalOptions, platform, name string, args []string) (any, error) {
	help := "Usage: shipit [global options] " + name + "\n"
	var notify bool
	var launchdIdentity string
	f := newFlags()
	if name == "daemon" {
		f.boolean("systemd-notify", &notify)
		f.text("launchd-identity", &launchdIdentity)
	}
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return helpText(help), nil
	} else if err != nil || f.NArg() != 0 || len(args) != 0 && args[0] == "--" {
		return nil, argumentError
	}
	if launchdIdentity != "" && (notify || !daemon.ValidServiceIdentity(launchdIdentity)) ||
		f.emptyValue("launchd-identity", launchdIdentity) {
		return nil, argumentError
	}
	_, settings, err := opts.settings()
	if err != nil {
		return nil, err
	}
	if name == "health" {
		return (daemon.Client{RuntimeDir: settings.RuntimeDir}).Health(ctx)
	}
	if notify {
		if platform != "linux" {
			return nil, service.ErrUnsupported
		}
		settings.OnReady = func(ctx context.Context) error {
			return service.NotifyReady(ctx, os.Getenv("NOTIFY_SOCKET"))
		}
	}
	if launchdIdentity != "" && platform == "darwin" {
		// Extend the launchd environment here so existing LaunchAgents remain valid.
		paths := filepath.SplitList(os.Getenv("PATH"))
		for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
			if !slices.Contains(paths, dir) {
				paths = append(paths, dir)
			}
		}
		_ = os.Setenv("PATH", strings.Join(paths, string(os.PathListSeparator)))
	}
	settings.ServiceID = launchdIdentity
	err = daemon.Run(ctx, settings)
	return daemonStatus{Status: "stopped"}, err
}

package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"strings"

	"github.com/contribyard/shipit/internal/service"
)

const serviceHelp = `Usage: shipit [global options] service <install|start|stop|status> [--unit-dir DIR]

Install registers a Linux systemd user unit or a macOS launchd user agent.
Start, stop and status use the installed definition's saved directories.
The optional unit directory must be absolute. On Linux it must be searched by the user manager.
`

type serviceHost struct {
	platform   string
	launchd    service.Launchd
	executable func() (string, error)
}

func localServiceHost(platform string) serviceHost {
	return serviceHost{platform: platform, launchd: service.LocalLaunchd(), executable: os.Executable}
}

func serviceCommand(ctx context.Context, opts globalOptions, host serviceHost, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		return helpText(serviceHelp), nil
	}
	action := args[0]
	switch action {
	case "install", "start", "stop", "status":
	default:
		return nil, argumentError
	}
	f := newFlags()
	var unitDir string
	f.text("unit-dir", &unitDir)
	if err := f.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return helpText(serviceHelp), nil
	} else if err != nil || f.NArg() != 0 || f.emptyValue("unit-dir", unitDir) {
		return nil, argumentError
	}
	if action != "install" && (opts.configDir != "" || opts.dataDir != "" || opts.runtimeDir != "") {
		return nil, argumentError
	}
	if err := service.Available(host.platform); err != nil {
		return nil, err
	}
	dir, err := serviceDirectory(host, unitDir)
	if err != nil {
		return nil, err
	}
	var paths service.DaemonPaths
	if action == "install" {
		paths, err = servicePaths(opts, host.executable)
		if err != nil {
			return nil, err
		}
	}
	return operateService(ctx, host, action, dir, paths)
}

func serviceDirectory(host serviceHost, explicit string) (string, error) {
	if host.platform == "darwin" {
		return host.launchd.Directory(explicit)
	}
	return service.UnitDir(explicit)
}

func operateService(ctx context.Context, host serviceHost, action, dir string, paths service.DaemonPaths) (service.Result, error) {
	if host.platform == "darwin" {
		return host.launchd.Run(ctx, action, dir, paths)
	}
	return service.Run(ctx, action, dir, paths)
}

func servicePaths(opts globalOptions, executable func() (string, error)) (service.DaemonPaths, error) {
	settings, runtimeDir, err := opts.directories()
	if err != nil {
		return service.DaemonPaths{}, err
	}
	program, err := executable()
	if err != nil {
		return service.DaemonPaths{}, service.ErrExecutable
	}
	// Keep the path components selected by configuration resolution. Cleaning
	// them could change the selected file when a symlink precedes '..'.
	configDir := strings.TrimSuffix(settings.ConfigFile, "/config.json")
	if configDir == "" {
		configDir = "/"
	}
	return service.DaemonPaths{
		Executable: program,
		ConfigDir:  configDir,
		DataDir:    settings.DataDir,
		RuntimeDir: runtimeDir,
	}, nil
}

var serviceProblems = map[service.Failure]problem{
	service.ErrUnsupported:        {"service_unsupported", "The user service requires systemd on Linux or launchd on macOS.", 1},
	service.ErrPath:               {"service_path", "The selected service directory or argument path is invalid.", 1},
	service.ErrExecutable:         {"service_executable", "The Shipit executable path cannot be used in the service definition.", 1},
	service.ErrUnitFile:           {"service_unit_file", "Unable to read or publish the user service file safely.", 1},
	service.ErrConflict:           {"service_conflict", "The user service file or manager definition conflicts with the managed Shipit service.", 6},
	service.ErrManagerUnavailable: {"service_manager_unavailable", "Unable to reach a supported user manager. Check the user session and service manager.", 3},
	service.ErrManagerTimeout:     {"service_manager_timeout", "The user manager did not respond within the time limit.", 3},
	service.ErrManagerOutput:      {"service_manager_output", "The user manager returned unexpected or oversized output.", 1},
	service.ErrManagerCommand:     {"service_manager_command", "The user manager rejected or failed the command.", 1},
	service.ErrNotInstalled:       {"service_not_installed", "The Shipit user service is not installed.", 5},
	service.ErrUnregistered:       {"service_unregistered", "The service definition is on disk but the user manager does not have its current registration.", 1},
	service.ErrPending:            {"service_pending", "The user manager reports a pending Shipit job or transition.", 1},
	service.ErrFailed:             {"service_failed", "The user manager reports the Shipit service failed. Check the user manager and daemon paths.", 1},
	service.ErrUnexpectedState:    {"service_unexpected_state", "The completed manager job did not produce the requested service state.", 1},
	service.ErrUncertain:          {"service_uncertain", "The dispatched service operation was interrupted. Check service status before trying another change.", 7},
	service.ErrNotify:             {"service_notification", "The daemon could not notify the user manager that it was ready.", 1},
}

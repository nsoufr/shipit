package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
)

const rootHelp = `Usage: shipit [global options] [<command>]

Run shipit with no command to open the overview, the control center for your
AI development work.

Commands
  init         Register a repository and install personal harness skills
  skills       Sync the project's flow skills into Codex and Claude
  daemon       Run the local daemon in the foreground
  health       Check daemon readiness
  service      Install, start, stop or inspect the user service
  flow         Inspect, validate or accept the project flow
  project      Manage local projects and execution control
  todoist      Authorize Todoist account access
  task         Manage local tasks, evidence and workflow
  pr-review    Verify and intake an open GitHub pull for QA
  merge        Request a normal GitHub pull merge
  inbox        Create, view, read or resolve local inbox entries
  session      Open or inspect a native task session
  help         Show this help
  metrics      Read persisted project flow and delivery metrics
  report       View daily reports and configure inbox delivery
  tad          Inspect monitoring and decide missed windows
  version      Print the Shipit version

Global options (before the command)
  --json               Write structured results and errors
  --config-dir DIR     Override the Shipit configuration directory
  --data-dir DIR       Override the Shipit data directory
  --runtime-dir DIR    Override the absolute daemon runtime directory

Run shipit <command> --help for command help.
`

type flags struct {
	*flag.FlagSet
	seen map[string]bool
}

func newFlags() flags {
	f := flag.NewFlagSet("shipit", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	return flags{FlagSet: f, seen: make(map[string]bool)}
}

func (f flags) Parse(args []string) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if len(arg) < 2 || arg[0] != '-' || arg == "--" {
			break
		}
		name, _, attached := strings.Cut(strings.TrimPrefix(arg[1:], "-"), "=")
		option := f.Lookup(name)
		if option == nil {
			break // Let flag report help or the unknown option.
		}
		boolean, isBool := option.Value.(interface{ IsBoolFlag() bool })
		if attached || isBool && boolean.IsBoolFlag() {
			continue
		}
		i++
		if i < len(args) && strings.HasPrefix(args[i], "-") {
			// Parse the preceding options, including --json, and leave this
			// option without a value so flag reports the missing argument.
			return f.FlagSet.Parse(args[:i])
		}
	}
	return f.FlagSet.Parse(args)
}

func (f flags) once(name string, set func(string) error) func(string) error {
	return func(value string) error {
		if f.seen[name] {
			return argumentError
		}
		f.seen[name] = true
		return set(value)
	}
}

func (f flags) text(name string, target *string) {
	f.Func(name, "", f.once(name, func(value string) error {
		*target = value
		return nil
	}))
}

func (f flags) boolean(name string, target *bool) {
	f.BoolFunc(name, "", f.once(name, func(value string) error {
		var err error
		*target, err = strconv.ParseBool(value)
		return err
	}))
}

func (f flags) emptyValue(name, value string) bool {
	return f.seen[name] && value == ""
}

func (opts globalOptions) settings() (config.Config, daemon.Config, error) {
	paths, runtime, err := opts.directories()
	if err != nil {
		return config.Config{}, daemon.Config{}, err
	}
	cfg, err := config.Load(paths.ConfigFile)
	return cfg, daemon.Config{DataDir: paths.DataDir, RuntimeDir: runtime, ConfigFile: paths.ConfigFile}, err
}

func (opts globalOptions) directories() (config.Paths, string, error) {
	paths, err := config.ResolvePaths(opts.configDir, opts.dataDir)
	if err != nil {
		return config.Paths{}, "", err
	}
	runtime, err := runtimeDirectory(opts.runtimeDir, "/tmp")
	return paths, runtime, err
}

func runtimeDirectory(explicit, systemTemp string) (string, error) {
	runtime := explicit
	if runtime == "" {
		runtime = os.Getenv("SHIPIT_RUNTIME_DIR")
	}
	if runtime == "" {
		if xdg := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(xdg) {
			return strings.TrimSuffix(xdg, "/") + "/shipit", nil
		}
		// macOS exposes /tmp through a symlink. The daemon checks the
		// canonical path and creates the per-user child with mode 0700.
		tmp, err := filepath.EvalSymlinks(systemTemp)
		if err != nil {
			return "", errors.Join(daemon.ErrUnsafePath, err)
		}
		return filepath.Join(tmp, "shipit-"+strconv.Itoa(os.Geteuid())), nil
	}
	if !filepath.IsAbs(runtime) {
		return "", daemon.ErrUnsafePath
	}
	return runtime, nil
}

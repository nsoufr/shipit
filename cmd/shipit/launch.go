package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
)

const launchHelp = `Usage: shipit [global options] project launch get [--project-id ID | --repo DIR]
       shipit [global options] project launch set [--project-id ID | --repo DIR]
           --harness claude|codex [--phase PHASE] [--model MODEL] [--effort LEVEL]
           [--permission MODE] [--sandbox MODE] [--approval POLICY]
           [--add-dir DIR ...] [--revision REVISION]
       shipit [global options] project launch unset [--project-id ID | --repo DIR]
           --harness claude|codex [--phase PHASE] [--field FIELD ...] [--revision REVISION]

Configure a project's Claude and Codex sessions in the overview and autopilot.
Each harness has a project default and optional per-phase overrides
(backlog, shaping, build, qa, ship, tad). A field resolves from the phase
override, else the harness default; the model last from the phase role's
route for that harness; otherwise the harness uses its own default.

  --effort      Claude: low, medium, high, xhigh, max
                Codex: none, minimal, low, medium, high, xhigh
  --permission  Claude permission mode: manual, acceptEdits, auto, dontAsk, plan
  --sandbox     Codex sandbox: read-only, workspace-write, danger-full-access
  --approval    Codex approval policy: on-request, never
  --add-dir     An absolute extra directory; repeat it to give several. It
                replaces the profile's list. Each must exist at launch.

Shipit refuses Claude Code bypassPermissions. Codex danger-full-access opts
into running without the Codex sandbox, with the user's full authority.
unset clears the named fields (model, effort, permission, sandbox, approval,
add-dirs), or the whole profile without --field. --revision refuses a change
when the configuration changed since get reported that revision.
`

var (
	launchUnregistered = problem{"launch_unregistered", "This project is not in the Shipit configuration. Run shipit init in its repository first.", 5}
	launchConflict     = problem{"conflict", "The configuration changed since that revision was read. Run shipit project launch get and retry.", 6}
	launchWrite        = problem{"configuration_write", "Shipit could not safely write config.json. Check its ownership and concurrent changes, then retry.", 1}
	launchUncertain    = problem{"configuration_write_uncertain", "The configuration may have been published. Run shipit project launch get before retrying.", 7}
)

// launchResult is a project's stored launch settings and the profile each
// harness and phase resolves to, at the configuration's revision.
type launchResult struct {
	Version   int                                                `json:"version"`
	ProjectID project.ID                                         `json:"project_id"`
	Revision  string                                             `json:"revision"`
	Changed   bool                                               `json:"changed"`
	Settings  map[config.Harness]config.HarnessLaunch            `json:"settings"`
	Resolved  map[config.Harness]map[string]config.LaunchProfile `json:"resolved"`
}

func launchCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText(launchHelp), nil
	}
	action := args[0]
	if action != "get" && action != "set" && action != "unset" {
		return nil, argumentError
	}
	var opts trackingOptions
	var harnessName string
	var change config.LaunchChange
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	if action != "get" {
		f.text("harness", &harnessName)
		f.text("phase", &change.Phase)
		f.text("revision", &change.Revision)
	}
	if action == "set" {
		f.text("model", &change.Set.Model)
		f.text("effort", &change.Set.Effort)
		f.text("permission", &change.Set.Permission)
		f.text("sandbox", &change.Set.Sandbox)
		f.text("approval", &change.Set.Approval)
		f.Func("add-dir", "", func(dir string) error {
			change.Set.AddDirs = append(change.Set.AddDirs, dir)
			return nil
		})
	}
	if action == "unset" {
		f.Func("field", "", func(field string) error {
			change.Unset = append(change.Unset, field)
			return nil
		})
	}
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(launchHelp), nil
	case err != nil || f.NArg() != 0 || !opts.validScopeOptions(f) || !launchFlagsValid(f, action, harnessName, change):
		return nil, argumentError
	}
	change.Harness = configHarnessName(harnessName)
	change.Clear = action == "unset" && len(change.Unset) == 0
	paths, _, err := global.directories()
	if err != nil {
		return nil, err
	}
	owner, err := opts.project(ctx)
	if err != nil {
		return nil, err
	}
	if action == "get" {
		cfg, revision, err := config.LoadRevision(paths.ConfigFile)
		if err != nil {
			return nil, err
		}
		return newLaunchResult(cfg, owner, revision, false)
	}
	cfg, revision, changed, err := config.ConfigureLaunch(paths.ConfigFile, owner, change)
	var setting config.LaunchSettingError
	if errors.As(err, &setting) {
		return nil, problem{"launch_setting", "Shipit refuses this launch setting: " + setting.Error() + ".", 4}
	}
	for _, known := range launchProblems {
		if errors.Is(err, known.err) {
			return nil, known.problem
		}
	}
	if err != nil {
		return nil, err
	}
	return newLaunchResult(cfg, owner, revision, changed)
}

var launchProblems = []struct {
	err     error
	problem problem
}{
	{config.ErrUnregistered, launchUnregistered},
	{config.ErrRevision, launchConflict},
	{config.ErrWrite, launchWrite},
	{config.ErrPublishUncertain, launchUncertain},
}

// launchFlagsValid checks the flags of a set or unset: a known harness and
// phase, at least one setting to set, and no value given empty.
func launchFlagsValid(f flags, action, harnessName string, change config.LaunchChange) bool {
	if action == "get" {
		return true
	}
	set := change.Set
	return configHarnessName(harnessName) != "" &&
		(change.Phase == "" && !f.seen["phase"] || slices.Contains(config.LaunchPhases, change.Phase)) &&
		(f.seen["revision"] == (change.Revision != "")) &&
		(action != "set" || !set.Empty() && !slices.Contains(set.AddDirs, "") && !f.blank(set))
}

// configHarnessName accepts claude, claude-code or codex.
func configHarnessName(name string) config.Harness {
	switch name {
	case "claude", "claude-code":
		return config.ClaudeCode
	case "codex":
		return config.Codex
	}
	return ""
}

// blank reports a set flag given an empty value.
func (f flags) blank(set config.LaunchProfile) bool {
	values := map[string]string{"model": set.Model, "effort": set.Effort, "permission": set.Permission,
		"sandbox": set.Sandbox, "approval": set.Approval}
	for name, value := range values {
		if f.emptyValue(name, value) {
			return true
		}
	}
	return false
}

func newLaunchResult(cfg config.Config, owner project.ID, revision string, changed bool) (launchResult, error) {
	if _, registered := cfg.Project(owner); !registered {
		return launchResult{}, launchUnregistered
	}
	result := launchResult{Version: 1, ProjectID: owner, Revision: revision, Changed: changed,
		Settings: cfg.LaunchSettings(owner), Resolved: make(map[config.Harness]map[string]config.LaunchProfile)}
	for _, h := range []config.Harness{config.ClaudeCode, config.Codex} {
		result.Resolved[h] = make(map[string]config.LaunchProfile, len(config.LaunchPhases))
		for _, phase := range config.LaunchPhases {
			result.Resolved[h][phase] = cfg.Launch(owner, h, phase)
		}
	}
	return result, nil
}

var launchHarnessNames = map[config.Harness]string{config.ClaudeCode: "Claude", config.Codex: "Codex"}

// describeLaunch is a profile's summary with its directories named, or
// what the harness does without one.
func describeLaunch(p config.LaunchProfile) string {
	dirs := p.AddDirs
	p.AddDirs = nil
	parts := []string{p.Summary()}
	if len(dirs) != 0 {
		parts = append(parts, "dirs "+strings.Join(dirs, ", "))
	}
	summary := strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
	if summary == "" {
		return "harness defaults"
	}
	return summary
}

func formatLaunch(result launchResult) string {
	var out strings.Builder
	state := "unchanged"
	if result.Changed {
		state = "changed"
	}
	fmt.Fprintf(&out, "Launch settings for project %s (revision %s, %s)\n", result.ProjectID, result.Revision, state)
	for _, h := range []config.Harness{config.ClaudeCode, config.Codex} {
		fmt.Fprintf(&out, "%s\n", launchHarnessNames[h])
		settings := result.Settings[h]
		fmt.Fprintf(&out, "  Default   %s\n", describeLaunch(settings.Default))
		for _, phase := range config.LaunchPhases {
			if override, ok := settings.Phases[phase]; ok {
				fmt.Fprintf(&out, "  %-9s %s\n", phase, describeLaunch(override))
			}
		}
		fmt.Fprintf(&out, "  Resolved\n")
		for _, phase := range config.LaunchPhases {
			fmt.Fprintf(&out, "    %-9s %s\n", phase, describeLaunch(result.Resolved[h][phase]))
		}
	}
	return out.String()
}

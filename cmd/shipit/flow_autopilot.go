package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

const autopilotHelp = "Usage: shipit flow autopilot <on|off> " + scopeHelp + " --phase NAME\n"

func autopilotCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		return helpText(autopilotHelp), nil
	}
	if args[0] != "on" && args[0] != "off" {
		return nil, argumentError
	}
	var opts trackingOptions
	var phase string
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	f.text("phase", &phase)
	if err := f.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return helpText(autopilotHelp), nil
	} else if err != nil || f.NArg() != 0 || !opts.validScopeOptions(f) || !flow.ValidName(phase) {
		return nil, argumentError
	}
	_, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := opts.project(ctx)
	if err != nil {
		return nil, err
	}
	if err := confirmFlowControl(ctx, fmt.Sprintf("Set autopilot %s for project %s, phase %s.", args[0], owner, phase)); err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: settings.RuntimeDir}
	view, err := client.Flow(ctx, owner, "")
	if err != nil {
		return nil, err
	}
	state, found := view.Autopilots[phase]
	if !found {
		return nil, tracking.ErrInvalid
	}
	if state.Enabled == (args[0] == "on") {
		return state, nil
	}
	return client.ToggleAutopilot(ctx, owner, phase, state.Revision)
}

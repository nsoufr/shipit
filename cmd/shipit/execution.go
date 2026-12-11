package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func executionCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText("Usage: shipit [global options] project execution <get|enable|pause>\n"), nil
	}
	action := args[0]
	if action != "get" && action != "enable" && action != "pause" {
		return nil, argumentError
	}

	var opts trackingOptions
	var actor string
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	syntax := scopeHelp
	mutates := action != "get"
	if mutates {
		f.text("revision", &opts.revision)
		f.text("actor", &actor)
		syntax += " --revision N --actor LABEL"
	}
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(fmt.Sprintf("Usage: shipit [global options] project execution %s %s\n", action, syntax)), nil
	case err != nil || f.NArg() != 0 || !opts.validScopeOptions(f):
		return nil, argumentError
	}
	var revision uint64
	if mutates {
		revision, err = strconv.ParseUint(opts.revision, 10, 64)
		if err != nil || !f.seen["actor"] {
			return nil, argumentError
		}
	}
	_, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := opts.project(ctx)
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: settings.RuntimeDir}
	if mutates {
		if !tracking.ValidInboxActor(actor) {
			return nil, tracking.ErrInvalid
		}
		if err := confirmFlowControl(ctx, fmt.Sprintf("Project %s execution: %s (revision %d).", owner, action, revision)); err != nil {
			return nil, err
		}
	}
	switch action {
	case "get":
		return client.GetProjectExecution(ctx, owner)
	case "enable":
		return client.EnableProjectExecution(ctx, owner, revision, actor)
	default: // pause
		return client.PauseProjectExecution(ctx, owner, revision, actor)
	}
}

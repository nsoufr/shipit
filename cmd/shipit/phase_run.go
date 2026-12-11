package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

const phaseRunHelp = "Usage: shipit [global options] flow run " + scopeHelp + " --phase NAME --input JSON [--task-id ID]\nInput is a JSON object of up to 16 KiB.\n"

func phaseRunCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	var opts trackingOptions
	var phase, input, taskID string
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	f.text("phase", &phase)
	f.text("input", &input)
	f.text("task-id", &taskID)
	parseErr := f.Parse(args)
	input = strings.TrimSpace(input)
	task := tracking.TaskID(taskID)
	switch {
	case errors.Is(parseErr, flag.ErrHelp):
		return helpText(phaseRunHelp), nil
	case parseErr != nil || f.NArg() != 0 || f.emptyValue("project-id", opts.projectID) ||
		f.emptyValue("repo", opts.repo) || opts.projectID != "" && opts.repo != "" ||
		f.emptyValue("task-id", taskID) || task != "" && !task.Valid() || !flow.ValidName(phase) || !daemon.ValidPhaseInput(input):
		return nil, argumentError
	}
	_, settings, err := global.settings()
	if errors.Is(err, config.ErrInvalid) {
		return nil, problem{"configuration_error", err.Error(), 1}
	}
	if err != nil {
		return nil, err
	}
	owner, err := opts.project(ctx)
	if err != nil {
		return nil, err
	}
	if os.Getenv(daemon.FlowLeaseEnv) == "" {
		if err := confirmFlowControl(ctx, fmt.Sprintf("Request a run for project %s, phase %s.", owner, phase)); err != nil {
			return nil, err
		}
	}
	return (daemon.Client{RuntimeDir: settings.RuntimeDir}).RunPhase(ctx, owner, phase, task, input)
}

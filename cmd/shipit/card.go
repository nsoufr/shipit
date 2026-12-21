package main

import (
	"context"
	"errors"
	"flag"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func cardCommand(ctx context.Context, global globalOptions, action string, args []string) (any, error) {
	report := action == "report"
	var opts trackingOptions
	var input tracking.CardUpdate
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	f.text("task-id", &opts.taskID)
	f.text("revision", &opts.revision)
	f.text("actor", &input.Actor)
	f.text("summary", &input.Summary)
	f.text("status", (*string)(&input.Status))
	syntax := " --phase NAME --status STATUS [--summary TEXT]"
	if report {
		f.text("to-phase", (*string)(&input.Phase))
		f.text("to-status", (*string)(&input.DestinationStatus))
		f.text("run-id", (*string)(&input.RunID))
		syntax = " --status STATUS --summary TEXT [--to-phase NAME [--to-status STATUS]] [--run-id RUN]"
	} else {
		f.text("phase", (*string)(&input.Phase))
	}
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return helpText("Usage: shipit [global options] task " + action + " " + decisionHelp + syntax + "\nSee shipit flow show for the statuses allowed in each phase.\n"), nil
	} else if err != nil || f.NArg() != 0 || !opts.validScopeOptions(f) ||
		f.emptyValue("to-phase", string(input.Phase)) || f.emptyValue("to-status", string(input.DestinationStatus)) ||
		f.emptyValue("run-id", string(input.RunID)) || !input.Valid(report) {
		return nil, argumentError
	}
	revision, err := positiveNumber(opts.revision)
	task := tracking.TaskID(opts.taskID)
	if err != nil || !task.Valid() {
		return nil, argumentError
	}
	cfg, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: settings.RuntimeDir}
	owner, err := opts.localProject(ctx, cfg, client)
	if err != nil {
		return nil, err
	}
	if report {
		return client.ReportCard(ctx, owner, task, revision, input)
	}
	return client.MoveCard(ctx, owner, task, revision, input)
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// cliActor labels manual triggers in the daemon audit unless --actor is given.
const cliActor = "cli"

const (
	triggerHelp       = "Usage: shipit [global options] flow trigger " + scopeHelp + " --phase NAME --task-id ID [--actor LABEL]\nRuns the phase's autopilot skill on the card now, even with the autopilot off.\n"
	scriptRestartHelp = "Usage: shipit [global options] flow script restart " + scopeHelp + " --phase NAME [--actor LABEL]\nStops the phase's supervised script and starts it again at once.\n"
	watchersRunHelp   = "Usage: shipit [global options] flow watchers run " + scopeHelp + " --phase NAME [--task-id ID] [--actor LABEL]\nRuns the phase's watchers now for one card, or for every card in the phase.\n"
)

type triggerOptions struct {
	scope  trackingOptions
	phase  string
	task   string
	actor  string
	client daemon.Client
	owner  project.ID
}

// parseTrigger reads the shared trigger flags and resolves the project.
// A nil result with a nil error means help was requested.
func parseTrigger(ctx context.Context, global globalOptions, args []string, task bool, help string) (*triggerOptions, any, error) {
	opts := triggerOptions{actor: cliActor}
	f := newFlags()
	f.text("project-id", &opts.scope.projectID)
	f.text("repo", &opts.scope.repo)
	f.text("phase", &opts.phase)
	f.text("actor", &opts.actor)
	if task {
		f.text("task-id", &opts.task)
	}
	err := f.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return nil, helpText(help), nil
	case err != nil || f.NArg() != 0 || !opts.scope.validScopeOptions(f) || !flow.ValidName(opts.phase) ||
		f.emptyValue("task-id", opts.task) || opts.task != "" && !tracking.TaskID(opts.task).Valid() || !tracking.ValidInboxActor(opts.actor):
		return nil, nil, argumentError
	}
	_, settings, err := global.settings()
	if errors.Is(err, config.ErrInvalid) {
		return nil, nil, problem{"configuration_error", err.Error(), 1}
	}
	if err != nil {
		return nil, nil, err
	}
	if opts.owner, err = opts.scope.project(ctx); err != nil {
		return nil, nil, err
	}
	opts.client = daemon.Client{RuntimeDir: settings.RuntimeDir}
	return &opts, nil, nil
}

func triggerCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	opts, help, err := parseTrigger(ctx, global, args, true, triggerHelp)
	if opts == nil {
		return help, err
	}
	if opts.task == "" {
		return nil, argumentError
	}
	task, err := opts.client.GetTask(ctx, opts.owner, tracking.TaskID(opts.task))
	if err != nil {
		return nil, err
	}
	if err := confirmFlowControl(ctx, fmt.Sprintf("Run the %s autopilot skill now on task %s (%q, revision %d) in project %s.",
		opts.phase, task.ID, task.Title, task.Revision, opts.owner)); err != nil {
		return nil, err
	}
	return opts.client.TriggerRun(ctx, opts.owner, opts.phase, task.ID, task.Revision, opts.actor)
}

func scriptCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		return helpText(scriptRestartHelp), nil
	}
	if args[0] != "restart" {
		return nil, argumentError
	}
	opts, help, err := parseTrigger(ctx, global, args[1:], false, scriptRestartHelp)
	if opts == nil {
		return help, err
	}
	if err := confirmFlowControl(ctx, fmt.Sprintf("Restart the %s script in project %s now.", opts.phase, opts.owner)); err != nil {
		return nil, err
	}
	return opts.client.RestartPhaseScript(ctx, opts.owner, opts.phase, opts.actor)
}

func watchersCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		return helpText(watchersRunHelp), nil
	}
	if args[0] != "run" {
		return nil, argumentError
	}
	opts, help, err := parseTrigger(ctx, global, args[1:], true, watchersRunHelp)
	if opts == nil {
		return help, err
	}
	subject := "every card"
	if opts.task != "" {
		subject = "task " + opts.task
	}
	if err := confirmFlowControl(ctx, fmt.Sprintf("Run the %s watchers now for %s in project %s.", opts.phase, subject, opts.owner)); err != nil {
		return nil, err
	}
	return opts.client.RunWatchersNow(ctx, opts.owner, opts.phase, tracking.TaskID(opts.task), opts.actor)
}

func formatScriptRestart(receipt daemon.ScriptRestartReceipt) string {
	if receipt.Stopped {
		return fmt.Sprintf("Restarted the %s script; its running process was stopped first.\n", receipt.Phase)
	}
	return fmt.Sprintf("Started the %s script; it was waiting out its crash backoff.\n", receipt.Phase)
}

func formatWatcherRun(receipt daemon.WatcherRunReceipt) string {
	runs := "runs"
	if receipt.Started == 1 {
		runs = "run"
	}
	return fmt.Sprintf("Started %d watcher %s; %d already running.\n", receipt.Started, runs, receipt.Running)
}

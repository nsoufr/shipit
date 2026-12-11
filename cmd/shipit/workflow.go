package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	attachTask       = "relationship attach"
	detachTask       = "relationship detach"
	reparentTask     = "relationship reparent"
	addDependency    = "relationship add-dependency"
	removeDependency = "relationship remove-dependency"
	getRelationships = "relationship get"

	releaseClaim  = "decision release-claim"
	getDecision   = "decision get"
	listDecisions = "decision list"

	revisionHelp = evidenceScopeHelp + " --revision N"
	decisionHelp = revisionHelp + " --actor LABEL"
)

var workflowUsage = map[string]string{
	attachTask:       evidenceScopeHelp + " --parent-id ID",
	detachTask:       evidenceScopeHelp + " --expected-parent-id ID",
	reparentTask:     evidenceScopeHelp + " --expected-parent-id ID --parent-id ID",
	addDependency:    evidenceScopeHelp + " --prerequisite-id ID",
	removeDependency: evidenceScopeHelp + " --prerequisite-id ID",
	getRelationships: evidenceScopeHelp,

	releaseClaim:  decisionHelp + " --run-id RUN --note TEXT [--resolve-inbox] [--confirm-live]",
	getDecision:   evidenceScopeHelp + " --version N",
	listDecisions: evidenceScopeHelp + pageHelp,
}

var workflowGroups = map[string]string{
	"relationship": "attach|detach|reparent|add-dependency|remove-dependency|get",
	"decision":     "get|list|release-claim",
}

type workflowOptions struct {
	trackingOptions
	parentID       string
	expectedParent string
	prerequisiteID string
	claim          tracking.ClaimReleaseInput
	number         uint64
}

func workflowCommand(ctx context.Context, global globalOptions, group string, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText(fmt.Sprintf("Usage: shipit [global options] task %s <%s>\n", group, workflowGroups[group])), nil
	}
	action := group + " " + args[0]
	syntax, found := workflowUsage[action]
	if !found {
		return nil, argumentError
	}
	var opts workflowOptions
	f := opts.workflowFlags(action)
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(fmt.Sprintf("Usage: shipit [global options] task %s %s\n", action, syntax)), nil
	case err != nil || f.NArg() != 0:
		return nil, argumentError
	}
	if err := opts.validateWorkflow(action, f); err != nil {
		return nil, err
	}
	cfg, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := opts.localProject(ctx, cfg, daemon.Client{RuntimeDir: settings.RuntimeDir})
	if err != nil {
		return nil, err
	}
	return opts.callWorkflow(ctx, daemon.Client{RuntimeDir: settings.RuntimeDir}, owner, action)
}

func (opts *workflowOptions) workflowFlags(action string) flags {
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	f.text("task-id", &opts.taskID)
	switch action {
	case attachTask, reparentTask:
		f.text("parent-id", &opts.parentID)
	}
	switch action {
	case detachTask, reparentTask:
		f.text("expected-parent-id", &opts.expectedParent)
	case addDependency, removeDependency:
		f.text("prerequisite-id", &opts.prerequisiteID)
	case getDecision:
		f.text("version", &opts.revision)
	case listDecisions:
		f.text("limit", &opts.limit)
		f.text("cursor", &opts.page.Cursor)
	case releaseClaim:
		f.text("revision", &opts.revision)
		f.text("actor", &opts.claim.Actor)
		f.text("run-id", (*string)(&opts.claim.RunID))
		f.text("note", &opts.claim.Note)
		f.boolean("resolve-inbox", &opts.claim.ResolveInbox)
		f.boolean("confirm-live", &opts.claim.ConfirmLive)
	}
	return f
}

func (opts *workflowOptions) validateWorkflow(action string, f flags) error {
	if !opts.validScopeOptions(f) || opts.taskID == "" ||
		f.Lookup("expected-parent-id") != nil && opts.expectedParent == "" ||
		f.Lookup("parent-id") != nil && opts.parentID == "" ||
		f.Lookup("prerequisite-id") != nil && opts.prerequisiteID == "" ||
		action == releaseClaim && (opts.claim.Actor == "" || opts.claim.RunID == "" || opts.claim.Note == "") {
		return argumentError
	}
	if action == getDecision || action == releaseClaim {
		n, err := positiveNumber(opts.revision)
		if err != nil {
			return err
		}
		opts.number = n
	}
	return opts.readPageLimit(f)
}

func positiveNumber(value string) (uint64, error) {
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil || n == 0 {
		return 0, argumentError
	}
	return n, nil
}

func (opts workflowOptions) callWorkflow(ctx context.Context, client daemon.Client, owner project.ID,
	action string) (any, error) {
	task := tracking.TaskID(opts.taskID)
	switch action {
	case attachTask:
		return client.AttachTask(ctx, owner, task, tracking.TaskID(opts.parentID))
	case detachTask:
		return client.DetachTask(ctx, owner, task, tracking.TaskID(opts.expectedParent))
	case reparentTask:
		return client.ReparentTask(ctx, owner, task, tracking.TaskID(opts.expectedParent), tracking.TaskID(opts.parentID))
	case addDependency:
		return client.AddDependency(ctx, owner, task, tracking.TaskID(opts.prerequisiteID))
	case removeDependency:
		return client.RemoveDependency(ctx, owner, task, tracking.TaskID(opts.prerequisiteID))
	case getRelationships:
		return client.GetTaskRelationships(ctx, owner, task)
	case getDecision:
		return client.GetTaskDecision(ctx, owner, task, opts.number)
	case listDecisions:
		return client.ListTaskDecisions(ctx, owner, task, opts.page)
	default: // releaseClaim is the remaining registered action.
		receipt, err := client.ReleaseInterruptedClaim(ctx, owner, task, opts.number, opts.claim)
		if receipt.Refused != nil {
			return nil, liveProcessProblem(*receipt.Refused)
		}
		return receipt, err
	}
}

// liveProcessProblem lists the processes found in the run's owned workspace.
func liveProcessProblem(check tracking.ProcessCheck) problem {
	var b strings.Builder
	fmt.Fprintf(&b, "Processes are still running in the run's owned workspace %s:", check.Directory)
	for _, process := range check.Processes {
		fmt.Fprintf(&b, " pid %d (%q);", process.PID, process.Command)
	}
	b.WriteString(" Shipit never signals them and cannot match them to the original launch. " +
		"Stop them and retry, or add --confirm-live to record your attestation that releasing the claim is safe anyway.")
	return problem{"claim_process_live", b.String(), 6}
}

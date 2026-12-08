package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"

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

	reportStep     = "workflow step"
	observePR      = "workflow observe-pr"
	externalReview = "workflow create-external-review"

	releaseTask     = "decision release"
	repairTask      = "decision repair"
	retryQA         = "decision retry-qa"
	returnToShaping = "decision return-to-shaping"
	stopTask        = "decision stop"
	getDecision     = "decision get"
	listDecisions   = "decision list"

	revisionHelp = evidenceScopeHelp + " --revision N"
	planHelp     = "--plan-artifact-id ID --plan-version N"
	prHelp       = "--pr-id ID --pr-head HEAD"
	reviewHelp   = "--source-commit OID --graph-revision REVISION"
	decisionHelp = revisionHelp + " --actor LABEL"
	subjectHelp  = " [" + planHelp + "] [" + prHelp + "]"
)

var workflowUsage = map[string]string{
	attachTask:       evidenceScopeHelp + " --parent-id ID",
	detachTask:       evidenceScopeHelp + " --expected-parent-id ID",
	reparentTask:     evidenceScopeHelp + " --expected-parent-id ID --parent-id ID",
	addDependency:    evidenceScopeHelp + " --prerequisite-id ID",
	removeDependency: evidenceScopeHelp + " --prerequisite-id ID",
	getRelationships: evidenceScopeHelp,

	reportStep:     revisionHelp + " --step STEP" + subjectHelp,
	observePR:      revisionHelp + " " + prHelp,
	externalReview: trackingUsage[taskCreate] + " " + prHelp,

	releaseTask:     decisionHelp + " " + planHelp + " [" + prHelp + "] [" + reviewHelp + "]",
	repairTask:      decisionHelp + subjectHelp,
	retryQA:         decisionHelp + subjectHelp + " [--pr-source ID]",
	returnToShaping: decisionHelp + subjectHelp,
	stopTask:        decisionHelp + subjectHelp,
	getDecision:     evidenceScopeHelp + " --version N",
	listDecisions:   evidenceScopeHelp + pageHelp,
}

var workflowGroups = map[string]string{
	"relationship": "attach|detach|reparent|add-dependency|remove-dependency|get",
	"workflow":     "step|observe-pr|create-external-review",
	"decision":     "release|repair|retry-qa|return-to-shaping|stop|get|list",
}

var humanActions = map[string]tracking.DecisionAction{
	releaseTask:     tracking.Release,
	repairTask:      tracking.Repair,
	retryQA:         tracking.RetryQA,
	returnToShaping: tracking.ReturnToShaping,
	stopTask:        tracking.Stop,
}

type workflowOptions struct {
	trackingOptions
	parentID       string
	expectedParent string
	prerequisiteID string
	step           string
	actor          string
	planID         string
	planVersion    string
	prSource       string
	pr             tracking.PRRevision
	plan           tracking.PlanVersion
	review         tracking.ReleaseReview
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
	priority, err := opts.validateWorkflow(action, f)
	if err != nil {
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
	return opts.callWorkflow(ctx, daemon.Client{RuntimeDir: settings.RuntimeDir}, owner, action, priority)
}

func (opts *workflowOptions) workflowFlags(action string) flags {
	if action == externalReview {
		f := opts.flags(taskCreate)
		opts.prFlags(f)
		return f
	}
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
	case reportStep:
		f.text("step", &opts.step)
	case getDecision:
		f.text("version", &opts.revision)
	case listDecisions:
		f.text("limit", &opts.limit)
		f.text("cursor", &opts.page.Cursor)
	}
	human := humanActions[action] != ""
	if human {
		f.text("actor", &opts.actor)
	}
	if human || action == reportStep || action == observePR {
		f.text("revision", &opts.revision)
		opts.prFlags(f)
	}
	if human || action == reportStep {
		f.text("plan-artifact-id", &opts.planID)
		f.text("plan-version", &opts.planVersion)
	}
	if action == retryQA {
		f.text("pr-source", &opts.prSource)
	}
	if action == releaseTask {
		f.text("source-commit", &opts.review.SourceCommit)
		f.text("graph-revision", &opts.review.GraphRevision)
	}
	return f
}

func (opts *workflowOptions) prFlags(f flags) {
	f.text("pr-id", &opts.pr.Identity)
	f.text("pr-head", &opts.pr.Revision)
}

func (opts *workflowOptions) validateWorkflow(action string, f flags) (tracking.Priority, error) {
	if !opts.validScopeOptions(f) || f.emptyValue("pr-source", opts.prSource) || action != externalReview && opts.taskID == "" ||
		f.Lookup("expected-parent-id") != nil && opts.expectedParent == "" ||
		f.Lookup("parent-id") != nil && opts.parentID == "" ||
		f.Lookup("prerequisite-id") != nil && opts.prerequisiteID == "" ||
		action == reportStep && opts.step == "" || humanActions[action] != "" && opts.actor == "" {
		return 0, argumentError
	}
	hasPR := f.seen["pr-id"]
	if hasPR != f.seen["pr-head"] || hasPR && (opts.pr.Identity == "" || opts.pr.Revision == "") ||
		(action == externalReview || action == observePR || opts.step == string(tracking.ReportBuildReady)) && !hasPR {
		return 0, argumentError
	}
	hasPlan := f.seen["plan-artifact-id"]
	if hasPlan != f.seen["plan-version"] || hasPlan && opts.planID == "" || action == releaseTask && !hasPlan {
		return 0, argumentError
	}
	if (f.seen["source-commit"] || f.seen["graph-revision"]) && !opts.review.Valid() {
		return 0, argumentError
	}
	if hasPlan {
		n, err := positiveNumber(opts.planVersion)
		if err != nil {
			return 0, err
		}
		opts.plan = tracking.PlanVersion{ArtifactID: tracking.ArtifactID(opts.planID), Version: n}
	}
	if f.Lookup("revision") != nil || f.Lookup("version") != nil {
		n, err := positiveNumber(opts.revision)
		if err != nil {
			return 0, err
		}
		opts.number = n
	}
	if action == externalReview {
		priority, _, err := opts.validate(taskCreate, f)
		return priority, err
	}
	return 0, opts.readPageLimit(f)
}

func positiveNumber(value string) (uint64, error) {
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil || n == 0 {
		return 0, argumentError
	}
	return n, nil
}

func (opts workflowOptions) callWorkflow(ctx context.Context, client daemon.Client, owner project.ID,
	action string, priority tracking.Priority) (any, error) {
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
	case externalReview:
		draft := tracking.NewTask{Title: opts.title, OriginalReport: opts.report, Priority: priority, Labels: opts.labels}
		return client.CreateExternalReview(ctx, owner, draft, opts.pr)
	case reportStep:
		return client.TransitionTask(ctx, owner, task, opts.number, tracking.WorkflowStep(opts.step), opts.plan, opts.pr)
	case observePR:
		return client.UpdatePRRevision(ctx, owner, task, opts.number, opts.pr)
	case getDecision:
		return client.GetTaskDecision(ctx, owner, task, opts.number)
	case listDecisions:
		return client.ListTaskDecisions(ctx, owner, task, opts.page)
	default:
		input := tracking.DecisionInput{Action: humanActions[action], Actor: opts.actor, Plan: opts.plan, PR: opts.pr, Review: opts.review, PRSource: opts.prSource}
		return client.RecordHumanDecision(ctx, owner, task, opts.number, input)
	}
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

type trackingAction string

const (
	projectCreate trackingAction = "project create"
	projectGet    trackingAction = "project get"
	projectUpdate trackingAction = "project update"
	projectList   trackingAction = "project list"
	taskCreate    trackingAction = "task create"
	taskGet       trackingAction = "task get"
	taskUpdate    trackingAction = "task update"
	taskList      trackingAction = "task list"
	taskSplit     trackingAction = "task split"
)

const scopeHelp = "[--project-id ID | --repo DIR]"

var trackingUsage = map[trackingAction]string{
	projectCreate: scopeHelp + " --name NAME [--description TEXT]",
	projectGet:    scopeHelp,
	projectUpdate: scopeHelp + " --revision N [--name NAME] [--description TEXT]",
	projectList:   "[--limit N] [--cursor CURSOR]",
	taskCreate:    scopeHelp + " --title TITLE [--original-report TEXT] [--phase NAME] [--pr-url HTTPS_URL] [--priority N] [--label LABEL ...]",
	taskGet:       scopeHelp + " --task-id ID",
	taskUpdate:    scopeHelp + " --task-id ID --revision N [--title TITLE] [--description TEXT] [--pr-url HTTPS_URL] [--priority N] [--label LABEL ... | --clear-labels]",
	taskList:      scopeHelp + " [--limit N] [--cursor CURSOR]",
	taskSplit:     scopeHelp + " --task-id PARENT --revision N --child-id ID --title TITLE --scope TEXT --actor LABEL " + "[--plan-artifact-id ID --plan-version N]",
}

type trackingOptions struct {
	projectID        string
	repo             string
	taskID           string
	name             string
	title            string
	description      string
	report           string
	phase            string
	prURL            string
	priority         string
	labels           []string
	clearLabels      bool
	revision         string
	limit            string
	page             tracking.PageRequest
	split            tracking.SplitInput
	childID          string
	splitPlanID      string
	splitPlanVersion string
}

func trackingCommand(ctx context.Context, global globalOptions, group string, args []string) (any, error) {
	if group == "project" && len(args) != 0 {
		switch args[0] {
		case "settings":
			return todoistCommand(ctx, global, append([]string{"status"}, args[1:]...))
		case "todoist":
			return todoistCommand(ctx, global, args[1:])
		case "launch":
			return launchCommand(ctx, global, args[1:])
		}
	}
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		help := "Usage: shipit [global options] " + group + " <create|get|update|list>\n" +
			"Run shipit " + group + " <action> --help for arguments.\n"
		if group == "task" {
			help += "Run shipit task comment --help or shipit task artifact --help for evidence commands.\n" +
				"Run shipit task relationship, decision, or split with --help for those commands.\n" +
				"Run shipit task move --help or shipit task report --help for free moves and skill reports.\n"
		} else {
			help += "Run shipit project execution --help for execution control.\n" +
				"Run shipit project launch --help for how the overview starts harness sessions.\n" +
				"Run shipit project settings to inspect tracking, or project todoist --help to configure synchronization.\n"
		}
		return helpText(help), nil
	}
	action := trackingAction(group + " " + args[0])
	syntax, found := trackingUsage[action]
	if !found {
		return nil, argumentError
	}
	var opts trackingOptions
	f := opts.flags(action)
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(fmt.Sprintf("Usage: shipit [global options] %s %s\n", action, syntax)), nil
	case err != nil || f.NArg() != 0:
		return nil, argumentError
	}

	priority, revision, err := opts.validate(action, f)
	if err != nil {
		return nil, err
	}
	cfg, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: settings.RuntimeDir}
	if action == projectList {
		return client.ListProjects(ctx, opts.page)
	}
	owner, err := opts.localProject(ctx, cfg, daemon.Client{RuntimeDir: settings.RuntimeDir})
	if err != nil {
		return nil, err
	}
	return opts.call(ctx, client, action, owner, f, priority, revision)
}

func (opts *trackingOptions) flags(action trackingAction) flags {
	f := newFlags()
	if action != projectList {
		f.text("project-id", &opts.projectID)
		f.text("repo", &opts.repo)
	}
	switch action {
	case projectCreate, projectUpdate:
		f.text("name", &opts.name)
	case taskCreate, taskUpdate:
		f.text("title", &opts.title)
		f.text("pr-url", &opts.prURL)
		f.text("priority", &opts.priority)
		f.Func("label", "", func(value string) error {
			opts.labels = append(opts.labels, value)
			return nil
		})
	}
	switch action {
	case projectCreate, projectUpdate, taskUpdate:
		f.text("description", &opts.description)
	}
	switch action {
	case projectUpdate, taskUpdate, taskSplit:
		f.text("revision", &opts.revision)
	}
	switch action {
	case taskGet, taskUpdate, taskSplit:
		f.text("task-id", &opts.taskID)
	}
	switch action {
	case taskCreate:
		f.text("original-report", &opts.report)
		f.text("phase", &opts.phase)
	case taskUpdate:
		f.boolean("clear-labels", &opts.clearLabels)
	case taskSplit:
		f.text("child-id", &opts.childID)
		f.text("title", &opts.split.Title)
		f.text("scope", &opts.split.Scope)
		f.text("actor", &opts.split.Actor)
		f.text("plan-artifact-id", &opts.splitPlanID)
		f.text("plan-version", &opts.splitPlanVersion)
	case projectList, taskList:
		f.text("limit", &opts.limit)
		f.text("cursor", &opts.page.Cursor)
	}
	return f
}

func (opts *trackingOptions) validate(action trackingAction, f flags) (tracking.Priority, uint64, error) {
	if !opts.validScopeOptions(f) || f.seen["clear-labels"] && len(opts.labels) != 0 ||
		action == projectCreate && !f.seen["name"] || action == taskCreate && !f.seen["title"] ||
		(action == taskGet || action == taskUpdate) && opts.taskID == "" || f.emptyValue("phase", opts.phase) {
		return 0, 0, argumentError
	}
	var revision uint64
	switch action {
	case projectUpdate, taskUpdate, taskSplit:
		var err error
		revision, err = strconv.ParseUint(opts.revision, 10, 64)
		if err != nil || revision == 0 {
			return 0, 0, argumentError
		}
	}
	switch action {
	case projectUpdate:
		if !f.seen["name"] && !f.seen["description"] {
			return 0, 0, argumentError
		}
	case taskUpdate:
		if !f.seen["title"] && !f.seen["description"] && !f.seen["priority"] && !f.seen["pr-url"] && len(opts.labels) == 0 && !opts.clearLabels {
			return 0, 0, argumentError
		}
	case taskSplit:
		if f.seen["plan-artifact-id"] || f.seen["plan-version"] {
			version, err := positiveNumber(opts.splitPlanVersion)
			if err != nil || opts.splitPlanID == "" {
				return 0, 0, argumentError
			}
			opts.split.SharedPlan = tracking.PlanVersion{ArtifactID: tracking.ArtifactID(opts.splitPlanID), Version: version}
		}
		opts.split.ChildID = tracking.TaskID(opts.childID)
		opts.split.ParentID, opts.split.ParentRevision = tracking.TaskID(opts.taskID), revision
		if !opts.split.Valid() {
			return 0, 0, argumentError
		}
	}

	if err := opts.readPageLimit(f); err != nil {
		return 0, 0, err
	}
	var priority tracking.Priority
	if f.seen["priority"] {
		n, err := strconv.ParseUint(opts.priority, 10, 8)
		if err != nil || n < uint64(tracking.P1) || n > uint64(tracking.P4) {
			return 0, 0, tracking.ErrInvalid
		}
		priority = tracking.Priority(n)
	}
	return priority, revision, nil
}

func (opts trackingOptions) validScopeOptions(f flags) bool {
	return !(f.seen["project-id"] && f.seen["repo"]) &&
		!f.emptyValue("project-id", opts.projectID) && !f.emptyValue("repo", opts.repo)
}

func (opts *trackingOptions) readPageLimit(f flags) error {
	if f.seen["limit"] {
		n, err := strconv.Atoi(opts.limit)
		if err != nil || n < 1 || n > tracking.MaxPageSize {
			return tracking.ErrInvalid
		}
		opts.page.Limit = n
	}
	return nil
}

func (opts trackingOptions) project(ctx context.Context) (project.ID, error) {
	if opts.projectID != "" {
		id := project.ID(opts.projectID)
		if !id.Valid() {
			return "", tracking.ErrInvalid
		}
		return id, nil
	}
	identity, err := project.Discover(ctx, opts.repo)
	return identity.ID, err
}

func (opts trackingOptions) localProject(ctx context.Context, cfg config.Config, client daemon.Client) (project.ID, error) {
	owner, err := opts.project(ctx)
	if err != nil {
		return "", err
	}
	if err := requireTrackedProject(ctx, cfg, client, owner); err != nil {
		return "", err
	}
	return owner, nil
}

// requireTrackedProject is the backend guard of the commands and of the MCP
// tools that read and write a project's cards: a project whose configured
// backend is not local needs an effective Todoist binding.
func requireTrackedProject(ctx context.Context, cfg config.Config, client daemon.Client, owner project.ID) error {
	if projectSettings, _ := cfg.Project(owner); projectSettings.Backend != config.Local {
		status, err := client.TodoistStatus(ctx, owner)
		if err != nil || status.Effective != "todoist" {
			return backendError
		}
	}
	return nil
}

func (opts trackingOptions) call(ctx context.Context, client daemon.Client, action trackingAction, owner project.ID,
	f flags, priority tracking.Priority, revision uint64) (any, error) {
	id := tracking.TaskID(opts.taskID)
	switch action {
	case projectCreate:
		return client.CreateProject(ctx, owner, tracking.ProjectDraft{Name: opts.name, Description: opts.description})
	case projectGet:
		return client.GetProject(ctx, owner)
	case projectUpdate:
		current, err := client.GetProject(ctx, owner)
		if err != nil {
			return nil, err
		}
		if current.Revision != revision {
			return nil, tracking.ErrConflict
		}
		draft := tracking.ProjectDraft{
			Name:        patchText(f.seen["name"], opts.name, current.Name),
			Description: patchText(f.seen["description"], opts.description, current.Description),
		}
		return client.UpdateProject(ctx, owner, revision, draft)
	case taskCreate:
		return client.CreateTask(ctx, owner, tracking.NewTask{
			Title: opts.title, OriginalReport: opts.report, Priority: priority, Labels: opts.labels,
			Phase: tracking.Phase(opts.phase), PRURL: opts.prURL,
		})
	case taskSplit:
		return client.SplitTask(ctx, owner, opts.split)
	case taskGet:
		return client.GetTask(ctx, owner, id)
	case taskUpdate:
		current, err := client.GetTask(ctx, owner, id)
		if err != nil {
			return nil, err
		}
		if current.Revision != revision {
			return nil, tracking.ErrConflict
		}
		if !f.seen["priority"] {
			priority = current.Priority
		}
		labels := opts.labels
		if len(labels) == 0 && !opts.clearLabels {
			labels = current.Labels
		}
		draft := tracking.TaskDraft{
			Title:       patchText(f.seen["title"], opts.title, current.Title),
			Description: patchText(f.seen["description"], opts.description, current.Description),
			Priority:    priority,
			Labels:      labels,
		}
		if f.seen["pr-url"] {
			draft.PRURL = &opts.prURL
		}
		return client.UpdateTask(ctx, owner, id, revision, draft)
	default: // taskList is the only remaining registered action.
		return client.ListTasks(ctx, owner, opts.page)
	}
}

func patchText(present bool, updated, current string) string {
	if present {
		return updated
	}
	return current
}

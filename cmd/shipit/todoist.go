package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/tracking/todoist"
)

var todoistUsage = map[string]string{
	"bind":       scopeHelp + " --remote-project ID [--section PHASE=ID ...]\nConnect first with shipit todoist login.",
	"status":     scopeHelp,
	"sync":       scopeHelp,
	"retry":      scopeHelp,
	"unbind":     scopeHelp + " --generation ID",
	"issues":     scopeHelp + " [--cursor CURSOR]",
	"operations": scopeHelp + " [--cursor CURSOR]",
	"resolve":    scopeHelp + " --issue ID --version N --decision ACTION",
	"map":        scopeHelp + " --generation ID --operation ID --remote-id ID",
}

func todoistCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText("Usage: shipit [global options] project todoist <bind|status|sync|retry|issues|operations|resolve|map|unbind>\n"), nil
	}
	action := args[0]
	syntax, found := todoistUsage[action]
	if !found {
		return nil, argumentError
	}
	var opts trackingOptions
	var setup todoist.Setup
	var remote, generation, cursor, issue, version, decision, operation string
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	switch action {
	case "bind":
		f.text("remote-project", &remote)
		f.text("origin", &setup.Origin)
		setup.Sections = make(map[tracking.Phase]todoist.ResourceID)
		f.Func("section", "", func(value string) error {
			phase, id, ok := strings.Cut(value, "=")
			p := tracking.Phase(phase)
			if !ok || id == "" || setup.Sections[p] != "" {
				return argumentError
			}
			setup.Sections[p] = todoist.ResourceID(id)
			return nil
		})
	case "unbind":
		f.text("generation", &generation)
	case "map":
		f.text("generation", &generation)
		f.text("operation", &operation)
		f.text("remote-id", &remote)
	case "issues", "operations":
		f.text("cursor", &cursor)
	case "resolve":
		f.text("issue", &issue)
		f.text("version", &version)
		f.text("decision", &decision)
	}
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(fmt.Sprintf("Usage: shipit [global options] project todoist %s %s\n", action, syntax)), nil
	case err != nil || f.NArg() != 0 || !opts.validScopeOptions(f):
		return nil, argumentError
	}
	_, paths, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := opts.project(ctx)
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: paths.RuntimeDir}
	switch action {
	case "bind":
		setup.RemoteProject = todoist.ResourceID(remote)
		return client.BindTodoist(ctx, owner, setup)
	case "unbind":
		return client.UnbindTodoist(ctx, owner, generation)
	case "status":
		return client.TodoistStatus(ctx, owner)
	case "map":
		return client.MapTodoistCreation(ctx, owner, generation, operation, todoist.ResourceID(remote))
	case "issues":
		return client.TodoistIssues(ctx, owner, cursor)
	case "operations":
		return client.TodoistOperations(ctx, owner, cursor)
	case "resolve":
		rev, err := strconv.ParseUint(version, 10, 64)
		if err != nil {
			return nil, argumentError
		}
		return client.ResolveTodoist(ctx, owner, issue, rev, decision)
	default:
		return client.SyncTodoist(ctx, owner, action == "retry")
	}
}

func formatTodoist(s todoist.SyncStatus) string {
	out := fmt.Sprintf("Tracking %s (configured %s, effective %q, source %s)\nTodoist setup %s, sync %s\n", s.Selected, s.Configured, s.Effective, s.Source, s.Setup, s.Sync)
	if s.Generation != "" {
		out += fmt.Sprintf("Binding %s to project %q\n", s.Generation, s.RemoteProject)
	}
	if s.Problem != "" {
		out += fmt.Sprintf("Sync problem %s\n", s.Problem)
	}
	return out
}

func formatTodoistIssue(i todoist.Issue) string {
	out := fmt.Sprintf("Conflict %s version %d, task %s revision %d, remote %q, inbox %s\n  %s\n  Decision %q\n",
		i.ID, i.Version, i.Task, i.TaskRevision, i.Remote, i.Inbox, i.Reason, i.Decision)
	if content := i.Content; content != nil {
		out += fmt.Sprintf("  Observed title %q, description %q, priority %d, labels %q\n",
			content.Title, content.Description, content.Priority, content.Labels)
	}
	if position := i.Placement; position != nil {
		out += fmt.Sprintf("  Observed project %q, section %q, parent %q, status %q, managed parent %q, completed %t, deleted %t, gap %q\n",
			position.Project, position.Section, position.Parent, position.Status, position.ManagedParent,
			position.Completed, position.Deleted, position.Gap)
	}
	return out
}

func formatTodoistOperation(o todoist.OperationStatus) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Operation %s %s, generation %s, task %s, attempts %d\n", o.ID, o.State, o.Generation, o.Task, o.Attempts)
	if o.Phase != "" {
		fmt.Fprintf(&out, "  Section for phase %s\n", o.Phase)
	}
	for _, cmd := range o.Commands {
		fmt.Fprintf(&out, "  Command %s %s, remote %q, HTTP %d, code %d\n", cmd.UUID, cmd.Outcome, cmd.ResourceID, cmd.HTTPStatus, cmd.ErrorCode)
	}
	return out.String()
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func mergeCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	var scope trackingOptions
	var force bool
	flags := newFlags()
	flags.text("project-id", &scope.projectID)
	flags.text("repo", &scope.repo)
	flags.boolean("force", &force)
	if len(args) >= 2 && args[len(args)-1] == "--force" {
		// Follow the public syntax while accepting the normal leading flag too.
		args = append([]string{"--force"}, args[:len(args)-1]...)
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return helpText("Usage: shipit [global options] merge " + scopeHelp + " <task-or-pr> [--force]\n"), nil
	} else if err != nil || flags.NArg() != 1 || !scope.validScopeOptions(flags) {
		return nil, argumentError
	}
	target := flags.Arg(0)
	owner, err := scope.project(ctx)
	if err != nil && (scope.repo != "" || tracking.TaskID(target).Valid() || !errors.Is(err, project.ErrNotRepository)) {
		return nil, err
	}
	_, cfg, err := global.settings()
	if err != nil {
		return nil, err
	}
	return (daemon.Client{RuntimeDir: cfg.RuntimeDir}).MergePR(ctx, target, owner, force)
}

func formatMerge(r tracking.MergeReceipt) string {
	out := fmt.Sprintf("GitHub pull %s/%s#%d merge intent %d: %s\nExpected head %s\n",
		r.Pull.Repository.Owner, r.Pull.Repository.Name, r.Pull.Number, r.Version, r.Status, r.Head)
	if r.ResultRevision != "" {
		out += "Provider merge response: " + r.ResultRevision + "\n"
	}
	if r.Observation.Revision != "" {
		out += "Independently observed merge: " + r.Observation.Revision + "\n"
	}
	if r.ConflictingEvidence() {
		out += "The provider reply and the independent observation disagree on the merged revision.\n"
	}
	if r.Failure != "" {
		out += fmt.Sprintf("Provider failure: %s (HTTP %d)\n", r.Failure, r.HTTPStatus)
	}
	for _, gate := range r.Gates {
		if gate.Bypassed {
			out += fmt.Sprintf("Bypassed %s %s: %s\n", gate.Name, gate.Context, gate.State)
		} else if gate.State != "passed" {
			out += fmt.Sprintf("%s %s: %s\n", gate.Name, gate.Context, gate.State)
		}
	}
	return out
}

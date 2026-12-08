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

func prReviewCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	var scope trackingOptions
	flags := newFlags()
	flags.text("project-id", &scope.projectID)
	flags.text("repo", &scope.repo)
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return helpText("Usage: shipit [global options] pr-review " + scopeHelp + " <pr-url>\n"), nil
	} else if err != nil || flags.NArg() != 1 || !scope.validScopeOptions(flags) {
		return nil, argumentError
	}
	owner, err := scope.project(ctx)
	if err != nil && (scope.repo != "" || !errors.Is(err, project.ErrNotRepository)) {
		return nil, err
	}
	_, cfg, err := global.settings()
	if err != nil {
		return nil, err
	}
	return (daemon.Client{RuntimeDir: cfg.RuntimeDir}).ReviewPR(ctx, flags.Arg(0), owner)
}

func formatPRReview(r tracking.PRIntakeReceipt) string {
	out := fmt.Sprintf("PR intake %s for task %s (%s/%s)\nhttps://github.com/%s/%s/pull/%d (GitHub pull ID %d)\nObserved head %s\nObserved base %s\n",
		r.Disposition, r.Task.ID, r.Task.Phase, r.Task.Status,
		r.Current.Subject.Pull.Repository.Owner, r.Current.Subject.Pull.Repository.Name, r.Current.Subject.Pull.Number,
		r.Current.Subject.ID, r.Current.Subject.Head.SHA, r.Current.Subject.Base.SHA)
	if r.Disposition == tracking.PRIntakeMismatch {
		out += fmt.Sprintf("Tracked head %s. Intake preserved the task subject.\n", r.Task.PR.Revision)
	}
	if r.Snapshot != nil {
		out += fmt.Sprintf("Pinned source %s\n", r.Snapshot.ID)
	}
	if r.ContextChanged {
		out += "Intake observed changes to the original PR or linked issue context.\n"
	}
	out += fmt.Sprintf("Observed source %s, %d linked issue references\n", r.Current.ID, len(r.Current.Context.Issues))
	if r.Task.ExternalReview && r.Task.Phase == tracking.PhaseQA && r.Task.Status == tracking.StatusFailed &&
		!r.Task.Stopped && r.Task.PR.Revision == r.Current.Subject.Head.SHA {
		out += "To select this source, run shipit task decision retry-qa with --pr-source " + r.Current.ID + " and the current task revision and PR.\n"
	}
	for _, gap := range r.Current.Context.Gaps {
		out += gap + "\n"
	}
	for _, issue := range r.Current.Context.Issues {
		if issue.Gap != "" {
			out += fmt.Sprintf("Issue #%d. %s\n", issue.Number, issue.Gap)
		}
	}
	return out
}

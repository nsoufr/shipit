package main

import (
	"context"
	"errors"
	"flag"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

const phaseReleaseHelp = "Usage: shipit flow release-claim " + scopeHelp + " --run-id ID --actor LABEL --note TEXT [--resolve-inbox] [--confirm-live]\n"

func releasePhaseClaimCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	var opts trackingOptions
	var input tracking.ClaimReleaseInput
	var run string
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	f.text("run-id", &run)
	f.text("actor", &input.Actor)
	f.text("note", &input.Note)
	f.boolean("resolve-inbox", &input.ResolveInbox)
	f.boolean("confirm-live", &input.ConfirmLive)
	err := f.Parse(args)
	input.RunID = tracking.RunID(run)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(phaseReleaseHelp), nil
	case err != nil || f.NArg() != 0 || !opts.validScopeOptions(f) || !input.Valid():
		return nil, argumentError
	}
	_, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := opts.project(ctx)
	if err != nil {
		return nil, err
	}
	receipt, err := (daemon.Client{RuntimeDir: settings.RuntimeDir}).ReleaseInterruptedClaim(ctx, owner, "", 0, input)
	if errors.Is(err, tracking.ErrClaimProcessLive) {
		return nil, liveProcessProblem(*receipt.Refused)
	}
	return receipt, err
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func probeHistoryCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	var opts trackingOptions
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	err := f.Parse(args)
	id := tracking.RunID(f.Arg(0))
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText("Usage: shipit [global options] project probe-history " + scopeHelp + " [RUN_ID]\n"), nil
	case err != nil || !opts.validScopeOptions(f) || f.NArg() > 1 || f.NArg() == 1 && !id.Valid():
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
	return (daemon.Client{RuntimeDir: settings.RuntimeDir}).GetProbeHistory(ctx, owner, id)
}

func formatProbe(view tracking.ProbeView) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Deployment probe %s (%s)\nSource revision %s\n", view.ID, view.State, view.Commit)
	if view.Reason != "" {
		fmt.Fprintln(&out, view.Reason)
	}
	if view.Current != nil {
		fmt.Fprintf(&out, "Current accepted version %d from %s\n", view.Current.Version, view.Current.RunID)
	}
	if view.Accepted != nil {
		fmt.Fprintf(&out, "This exact candidate was accepted as version %d\n", view.Accepted.Version)
	}
	if candidate := view.Candidate; candidate != nil {
		fmt.Fprintf(&out, "SHA-256 %s\nShell syntax %s\nProtocol %s\n", view.Digest, candidate.Syntax, candidate.Protocol)
		for _, source := range candidate.Sources {
			fmt.Fprintf(&out, "  %s (Git blob %s)\n", source.Path, source.Blob)
		}
		fmt.Fprintf(&out, "Services %v\nEnvironments %v\n", candidate.Services, candidate.Environments)
		for _, observation := range candidate.Observations {
			fmt.Fprintf(&out, "  Observation %s\n", observation)
		}
		for i, gap := range candidate.Gaps {
			requirement := candidate.GapRequirement(i+1, gap)
			switch requirement.Kind {
			case tracking.ProbeGapRuntimeUntested:
				fmt.Fprintf(&out, "  Gap %d (runtime untested) %s\n", i+1, gap)
			case tracking.ProbeGapRequiredTarget:
				fmt.Fprintf(&out, "  Gap %d (requires deployed revision evidence for %q in %q) %s\n", i+1, requirement.Service, requirement.Environment, gap)
			default:
				fmt.Fprintf(&out, "  Gap %d (unclassified, delivery remains unknown) %s\n", i+1, gap)
			}
		}
		fmt.Fprintf(&out, "Script (%d bytes)\n%s\n", len(candidate.Script), candidate.Script)
	}
	return out.String()
}

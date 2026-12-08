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

const probeHelp = `Usage: shipit [global options] project probe <action> [--project-id ID | --repo DIR]

  investigate       Start explicit deployment-probe setup
  show [RUN]        Read exact candidate bytes and validation evidence
  accept RUN TOKEN  Accept the displayed candidate with its versioned token
  cancel RUN        Request cancellation of the exact investigation
`

func deploymentProbeCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 {
		return helpText(probeHelp), nil
	}
	var opts trackingOptions
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	action := args[0]
	switch action {
	case "help", "-h", "--help":
		if len(args) != 1 {
			return nil, argumentError
		}
		return helpText(probeHelp), nil
	case "investigate", "show", "accept", "cancel":
	default:
		return nil, argumentError
	}
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(probeHelp), nil
	case err != nil || !opts.validScopeOptions(f):
		return nil, argumentError
	}
	switch action {
	case "investigate":
		if f.NArg() != 0 {
			return nil, argumentError
		}
	case "show":
		if f.NArg() > 1 {
			return nil, argumentError
		}
	case "accept":
		if f.NArg() != 2 || f.Arg(1) == "" {
			return nil, argumentError
		}
	case "cancel":
		if f.NArg() != 1 {
			return nil, argumentError
		}
	}
	id := tracking.RunID(f.Arg(0))
	if f.NArg() > 0 && !id.Valid() {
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
	client := daemon.Client{RuntimeDir: settings.RuntimeDir}
	return client.Probe(ctx, action, owner, id, f.Arg(1))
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
	if view.Token != "" {
		fmt.Fprintf(&out, "Review the script and validation evidence before accepting.\nshipit project probe accept --project-id %s %s %s\n", view.ProjectID, view.ID, view.Token)
	}
	return out.String()
}

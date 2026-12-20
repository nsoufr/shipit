package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

const flowHelp = "Usage: shipit [global options] flow <show|validate|accept|run|trigger|autopilot|script|watchers|release-claim> " + scopeHelp + "\nUse --digest SHA256 with accept to consent to the repository snapshot shown by validate.\n"

func flowCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		return helpText(flowHelp), nil
	}
	action := args[0]
	if action == "run" {
		return phaseRunCommand(ctx, global, args[1:])
	}
	if action == "autopilot" {
		return autopilotCommand(ctx, global, args[1:])
	}
	switch action {
	case "trigger":
		return triggerCommand(ctx, global, args[1:])
	case "script":
		return scriptCommand(ctx, global, args[1:])
	case "watchers":
		return watchersCommand(ctx, global, args[1:])
	}
	if action == "release-claim" {
		return releasePhaseClaimCommand(ctx, global, args[1:])
	}
	if action != "show" && action != "validate" && action != "accept" {
		return nil, argumentError
	}
	var opts trackingOptions
	var digest string
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	if action == "accept" {
		f.text("digest", &digest)
	}
	if err := f.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return helpText(flowHelp), nil
	} else if err != nil || f.NArg() != 0 || f.emptyValue("project-id", opts.projectID) || f.emptyValue("repo", opts.repo) ||
		opts.projectID != "" && opts.repo != "" || action == "accept" && !flow.ValidDigest(digest) {
		return nil, argumentError
	}
	_, settings, err := global.settings()
	if errors.Is(err, config.ErrInvalid) {
		return nil, problem{"configuration_error", err.Error(), 1}
	}
	if err != nil {
		return nil, err
	}
	owner, err := opts.project(ctx)
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: settings.RuntimeDir}
	if digest != "" {
		if err := requireFlowTerminal(); err != nil {
			return nil, err
		}
		review, err := client.Flow(ctx, owner, "")
		if err != nil {
			return nil, err
		}
		if review.Repository == nil || digest != review.Repository.Digest {
			return nil, tracking.ErrConflict
		}
		manifest, _ := json.MarshalIndent(review.Repository, "", "  ")
		if err := confirmFlowControl(ctx, fmt.Sprintf("Accept this repository flow for project %s?\n%s", owner, manifest)); err != nil {
			return nil, err
		}
	}
	view, err := client.Flow(ctx, owner, digest)
	if err != nil {
		return nil, err
	}
	if action == "validate" && view.Problem != "" {
		return nil, problem{"invalid_flow", view.Problem, 4}
	}
	return view, nil
}

func formatFlow(view tracking.FlowView) string {
	var output strings.Builder
	fmt.Fprintf(&output, "Flow %s (%s)\nPhases: %s\nDone: %s\n", view.Name, view.Source,
		strings.Join(view.Definition.Names(), " → "), view.Definition.Done)
	encoded, _ := json.MarshalIndent(view.Definition, "", "  ")
	fmt.Fprintln(&output, string(encoded))
	if view.Repository != nil {
		encoded, _ := json.MarshalIndent(view.Repository, "", "  ")
		fmt.Fprintf(&output, "Repository digest: %s\n%s\n", view.Repository.Digest, encoded)
	}
	for _, phase := range view.Definition.Phases {
		fmt.Fprintf(&output, "Statuses %s: %s\n", phase.Name, strings.Join(phase.EffectiveStatuses(), ", "))
		if label := view.AutopilotLabel(tracking.Phase(phase.Name)); label != "" {
			fmt.Fprintf(&output, "Autopilot %s: %s\n", phase.Name, label)
		}
	}
	if view.AcceptedDigest != "" {
		fmt.Fprintf(&output, "Accepted digest: %s\n", view.AcceptedDigest)
	}
	if len(view.Paused) != 0 {
		fmt.Fprintf(&output, "Paused phases: %s\n", strings.Join(view.Paused, ", "))
	}
	if view.Problem != "" {
		fmt.Fprintf(&output, "Flow problem: %s\n", view.Problem)
	}
	return output.String()
}

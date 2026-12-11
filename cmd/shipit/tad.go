package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

const tadTaskHelp = scopeHelp + " --task-id ID"
const tadWindowHelp = tadTaskHelp + " --schedule-id ID --window N"

var tadUsage = map[string]string{
	"list":    tadTaskHelp + " [--schedule-id ID]",
	"history": tadWindowHelp + pageHelp,
}

type tadOptions struct {
	trackingOptions
	schedule string
	window   int
}

func (o *tadOptions) flags(action string) flags {
	f := newFlags()
	f.text("repo", &o.repo)
	f.text("project-id", &o.projectID)
	f.text("task-id", &o.taskID)
	f.text("schedule-id", &o.schedule)
	if action == "history" {
		f.Func("window", "", f.once("window", func(raw string) error {
			var err error
			o.window, err = strconv.Atoi(raw)
			return err
		}))
		f.text("cursor", &o.page.Cursor)
		f.text("limit", &o.limit)
	}
	return f
}

func (o *tadOptions) validate(f flags, action string) error {
	if !o.validScopeOptions(f) || !tracking.TaskID(o.taskID).Valid() ||
		f.emptyValue("schedule-id", o.schedule) || o.schedule != "" && !tracking.ValidTADScheduleID(o.schedule) {
		return argumentError
	}
	if action == "history" && (o.schedule == "" || o.window < 1) {
		return argumentError
	}
	return o.readPageLimit(f)
}

func tadCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText("Usage: shipit [global options] tad <list|history>\n"), nil
	}
	action := args[0]
	usage, ok := tadUsage[action]
	if !ok {
		return nil, argumentError
	}
	var opts tadOptions
	f := opts.flags(action)
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(fmt.Sprintf("Usage: shipit [global options] tad %s %s\n", action, usage)), nil
	case err != nil || f.NArg() != 0:
		return nil, argumentError
	}
	if err := opts.validate(f, action); err != nil {
		return nil, err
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
	task := tracking.TaskID(opts.taskID)
	if action == "list" {
		return client.InspectTAD(ctx, owner, task, opts.schedule)
	}
	return client.ListTADDecisions(ctx, owner, task, opts.schedule, opts.window, opts.page)
}

func formatTADSource(s tracking.TADSource) string {
	return fmt.Sprintf("  Released artifact %s version %d, release decision %d\n  PR context %s, QA run %s, QA report %s version %d\n",
		s.ReleasePlan.ArtifactID, s.ReleasePlan.Version, s.ReleaseDecision, s.PRSource, s.QARun, s.QAReport.ID, s.QAReport.Version)
}

func formatTADPlan(p tracking.TADPlan) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Monitoring plan %d for task %s. Published by %q at %s\n", p.Version, p.TaskID, p.Actor, p.At.Format(time.RFC3339Nano))
	out.WriteString(formatTADSource(p.Source))
	fmt.Fprintf(&out, "  Instructions %q\n  Environment %q, capability %q\n  Offset override in seconds %v\n",
		p.Instructions, p.Environment, p.Capability, p.Offsets)
	for _, check := range p.Checks {
		fmt.Fprintf(&out, "  Check %q on %q runs %q. Expected %q, defect signature %q.\n",
			check.ID, check.Service, check.Command, check.Expected, check.Defect)
	}
	return out.String()
}

func formatTAD(v tracking.TADView) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Monitoring for task %s, task revision %d, current plan version %d\n", v.TaskID, v.TaskRevision, v.PlanVersion)
	out.WriteString(formatTADSource(v.Source))
	if v.BlockedReason != "" {
		fmt.Fprintln(&out, v.BlockedReason)
	}
	if v.ExecutionGap != "" {
		fmt.Fprintln(&out, v.ExecutionGap)
	}
	if v.Plan != nil {
		out.WriteString(formatTADPlan(*v.Plan))
	}
	if s := v.Schedule; s != nil {
		fmt.Fprintf(&out, "Schedule %s (plan %d), deployment %s, revision %s\n  Anchor %s (%s), task confirmed at %s\n",
			s.ID, s.PlanVersion, s.DeploymentID, s.Subject.MergedRevision, s.Anchor.Format(time.RFC3339Nano),
			s.AnchorSource, s.ConfirmedAt.Format(time.RFC3339Nano))
		for _, gap := range s.Gaps {
			fmt.Fprintln(&out, "  "+gap)
		}
		for i, job := range s.Jobs {
			fmt.Fprintf(&out, "  Window %d %s. Due %s, intent %s, revision %d, decision version %d\n",
				i+1, job.State, job.Due.Format(time.RFC3339Nano), job.Intent.Format(time.RFC3339Nano), job.Revision, job.Decision)
		}
	}
	for _, attempt := range v.Attempts {
		formatTADAttempt(&out, attempt)
	}
	return out.String()
}

func formatTADAttempt(out *strings.Builder, attempt tracking.TADAttempt) {
	fmt.Fprintf(out, "  Window %d run %s, harness %s, model %q, reserved %s\n",
		attempt.Window, attempt.RunID, attempt.Route.Harness, attempt.Route.Model, attempt.ReservedAt.Format(time.RFC3339Nano))
	if !attempt.LaunchAt.IsZero() {
		fmt.Fprintf(out, "    Launch intent %s\n", attempt.LaunchAt.Format(time.RFC3339Nano))
	}
	if attempt.Outcome != "" {
		fmt.Fprintf(out, "    Result %s. %s\n", attempt.Outcome, attempt.Reason)
	}
	if !attempt.ObservedAt.IsZero() {
		fmt.Fprintf(out, "    Observed at %s\n", attempt.ObservedAt.Format(time.RFC3339Nano))
	}
	if attempt.Evidence != nil {
		fmt.Fprintf(out, "    Native evidence %s version %d\n", attempt.Evidence.ID, attempt.Evidence.Version)
	}
	for _, observation := range attempt.Readings {
		fmt.Fprintf(out, "    Check %q %s (tool %q). %s\n", observation.Check, observation.Outcome, observation.ToolID, observation.Reason)
		if r := observation.Reading; r != nil {
			fmt.Fprintf(out, "      Observed %q for service %q in %q, deployment %q revision %s\n",
				r.Value, r.Service, r.Environment, r.Deployment, r.Revision)
		}
		if observation.DefectTask != "" {
			fmt.Fprintf(out, "      Linked Backlog task %s\n", observation.DefectTask)
		}
	}
}

func formatTADDecision(d tracking.TADDecision) string {
	text := fmt.Sprintf("Recorded %s decision %d for schedule %s, window %d, by %q at %s. Original due %s.\n",
		d.Action, d.Version, d.ScheduleID, d.Window, d.Actor, d.DecidedAt.Format(time.RFC3339Nano), d.DueAt.Format(time.RFC3339Nano))
	if !d.IntentAt.IsZero() {
		text += fmt.Sprintf("Requested observation time %s.\n", d.IntentAt.Format(time.RFC3339Nano))
	}
	return text
}

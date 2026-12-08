package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

const tadTaskHelp = scopeHelp + " --task-id ID"
const tadWindowHelp = tadTaskHelp + " --schedule-id ID --window N"
const tadDecisionHelp = tadWindowHelp + " --revision N --actor LABEL"

var tadUsage = map[string]string{
	"list":       tadTaskHelp + " [--schedule-id ID]",
	"plan":       tadTaskHelp + " --revision TASK_REVISION --plan-version N --actor LABEL [--instructions TEXT] [--environment NAME] [--capability NAME] [--checks-file PATH] [--offsets SECONDS,...] [--release-artifact ID --release-version N --release-decision N] [--pr-source ID] [--qa-run ID --qa-report ID --qa-report-version N]",
	"history":    tadWindowHelp + pageHelp,
	"run":        tadDecisionHelp,
	"skip":       tadDecisionHelp,
	"reschedule": tadDecisionHelp + " --at RFC3339",
}

type tadOptions struct {
	trackingOptions
	schedule    string
	checksFile  string
	window      int
	revisionNum uint64
	planVersion uint64
	plan        tracking.TADPlanInput
	decision    tracking.TADDecisionInput
}

func tadUint(f flags, name string, value *uint64) {
	f.Func(name, "", f.once(name, func(raw string) error {
		var err error
		*value, err = strconv.ParseUint(raw, 10, 64)
		return err
	}))
}

func (o *tadOptions) flags(action string) flags {
	f := newFlags()
	f.text("repo", &o.repo)
	f.text("project-id", &o.projectID)
	f.text("task-id", &o.taskID)
	if action == "plan" {
		tadUint(f, "revision", &o.revisionNum)
		tadUint(f, "plan-version", &o.planVersion)
		f.text("actor", &o.plan.Actor)
		f.text("instructions", &o.plan.Instructions)
		f.text("environment", &o.plan.Environment)
		f.text("capability", &o.plan.Capability)
		f.text("checks-file", &o.checksFile)
		f.text("release-artifact", (*string)(&o.plan.Source.ReleasePlan.ArtifactID))
		tadUint(f, "release-version", &o.plan.Source.ReleasePlan.Version)
		tadUint(f, "release-decision", &o.plan.Source.ReleaseDecision)
		f.text("pr-source", &o.plan.Source.PRSource)
		f.text("qa-run", (*string)(&o.plan.Source.QARun))
		f.text("qa-report", (*string)(&o.plan.Source.QAReport.ID))
		tadUint(f, "qa-report-version", &o.plan.Source.QAReport.Version)
		f.Func("offsets", "", f.once("offsets", o.offsets))
		return f
	}
	f.text("schedule-id", &o.schedule)
	if action == "list" {
		return f
	}
	f.Func("window", "", f.once("window", func(raw string) error {
		var err error
		o.window, err = strconv.Atoi(raw)
		return err
	}))
	if action == "history" {
		f.text("cursor", &o.page.Cursor)
		f.text("limit", &o.limit)
		return f
	}
	tadUint(f, "revision", &o.decision.Revision)
	f.text("actor", &o.decision.Actor)
	if action == "reschedule" {
		f.Func("at", "", f.once("at", func(raw string) error {
			encoded, _ := json.Marshal(raw)
			var at time.Time
			err := tracking.UnmarshalTADTime(encoded, &at)
			o.decision.At = at.UTC()
			return err
		}))
	}
	return f
}

func (o *tadOptions) offsets(value string) error {
	for _, part := range strings.Split(value, ",") {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return argumentError
		}
		o.plan.Offsets = append(o.plan.Offsets, n)
	}
	return nil
}

func (o *tadOptions) validate(f flags, action string) error {
	if !o.validScopeOptions(f) || !tracking.TaskID(o.taskID).Valid() ||
		f.emptyValue("schedule-id", o.schedule) || o.schedule != "" && !tracking.ValidTADScheduleID(o.schedule) {
		return argumentError
	}
	switch action {
	case "plan":
		if o.revisionNum == 0 || !f.seen["plan-version"] || !o.plan.Valid() || f.emptyValue("checks-file", o.checksFile) {
			return argumentError
		}
	case "list":
		return nil
	default:
		if !tracking.ValidTADWindow(o.schedule, o.window) {
			return argumentError
		}
		if action == "history" {
			return o.readPageLimit(f)
		}
		o.decision.Action = tracking.TADAction(action)
		if !o.decision.Valid() {
			return argumentError
		}
	}
	return nil
}

func tadCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText("Usage: shipit [global options] tad <list|plan|history|run|skip|reschedule>\n"), nil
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
	switch action {
	case "list":
		return client.InspectTAD(ctx, owner, task, opts.schedule)
	case "plan":
		if opts.checksFile != "" {
			opts.plan.Checks, err = readTADChecks(opts.checksFile)
			if err != nil {
				return nil, err
			}
		}
		return client.PublishTADPlan(ctx, owner, task, opts.revisionNum, opts.planVersion, opts.plan)
	case "history":
		return client.ListTADDecisions(ctx, owner, task, opts.schedule, opts.window, opts.page)
	default:
		return client.DecideTAD(ctx, owner, task, opts.schedule, opts.window, opts.decision)
	}
}

func readTADChecks(path string) ([]tracking.TADCheck, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, argumentError
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, argumentError
	}
	data, err := io.ReadAll(io.LimitReader(file, tracking.MaxTADChecksFile+1))
	if err == nil {
		if checks, err := tracking.DecodeTADChecks(data); err == nil {
			return checks, nil
		}
	}
	return nil, argumentError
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

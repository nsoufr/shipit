package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

const metricsHelp = "Usage: shipit [global options] metrics " + scopeHelp + " --from RFC3339 --to RFC3339\n"

func metricsCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	var scope trackingOptions
	var from, to string
	f := newFlags()
	f.text("project-id", &scope.projectID)
	f.text("repo", &scope.repo)
	f.text("from", &from)
	f.text("to", &to)
	err := f.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return helpText(metricsHelp), nil
	}
	if err != nil || f.NArg() != 0 || !scope.validScopeOptions(f) {
		return nil, argumentError
	}
	start, err := time.Parse(time.RFC3339Nano, from)
	if err != nil {
		return nil, argumentError
	}
	end, err := time.Parse(time.RFC3339Nano, to)
	if err != nil {
		return nil, argumentError
	}
	_, runtime, err := global.directories()
	if err != nil {
		return nil, err
	}
	owner, err := scope.project(ctx)
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: runtime}
	report, err := client.QueryMetrics(ctx, tracking.MetricsQuery{ProjectID: owner, From: start, To: end})
	if errors.Is(err, tracking.ErrMetricsEvidenceLimit) {
		return nil, problem{"metrics_evidence_limit", "The retained project history exceeds the metrics replay limit.", 1}
	}
	return report, err
}

func formatMetrics(r tracking.MetricsReport) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Metrics for %s\nWindow [%s, %s), evidence as of %s\nEvidence watermark %d of %d\n",
		r.ProjectID, r.From.Format(time.RFC3339Nano), r.To.Format(time.RFC3339Nano), r.AsOf.Format(time.RFC3339Nano),
		r.EvidenceWatermark, r.SourceWatermark)
	if !r.CaughtUp {
		out.WriteString("Metrics evidence is catching up. Repeat the query for a complete result.\n")
		return out.String()
	}
	formatFlowMetrics(&out, "Implementation", r.Implementation)
	formatFlowMetrics(&out, "Aggregate parents", r.AggregateParents)
	formatFlowMetrics(&out, "External PR reviews", r.ExternalPRReviews)
	d, h := r.Deployments, r.History
	fmt.Fprintf(&out, "Deployments: %d with actual time. %d first confirmed (%d without actual timing).\n",
		d.Actual, d.FirstObserved, d.ObservedWithoutActual)
	formatMonitorMetrics(&out, "Project", r.Monitoring)
	formatMonitorMetrics(&out, "Unclassified", r.UnclassifiedTAD)
	fmt.Fprintf(&out, "History gaps: %d imported task origins, %d workflow histories, %d legacy aggregate receipts.\n",
		h.ImportedTasks, h.WorkflowGaps, h.LegacyAggregateReceipts)
	return out.String()
}

func formatFlowMetrics(out *strings.Builder, name string, f tracking.FlowMetrics) {
	fmt.Fprintf(out, "%s: %d delivered (%d actual, %d confirmed). %d WIP at window end, %.3f WIP task-seconds.\n",
		name, f.Delivered, f.ActualDeliveryTime, f.ConfirmationTime, f.WIPAtEnd, f.WIPTaskSeconds)
	fmt.Fprintf(out, "  Lead time: %s. Build cycle: %s.\n", formatMetricDuration(f.LeadTime), formatMetricDuration(f.BuildCycle))
	fmt.Fprintf(out, "  Queue %.3fs, user wait %.3fs, blocked %.3fs. Rework: %d repair, %d return to shaping, %d retry QA.\n",
		f.QueueSeconds, f.UserWaitSeconds, f.BlockedSeconds, f.Rework[tracking.Repair], f.Rework[tracking.ReturnToShaping], f.Rework[tracking.RetryQA])
	fmt.Fprintf(out, "  Phase seconds: backlog %.3f, shaping %.3f, build %.3f, QA %.3f, ship %.3f, TAD %.3f.\n",
		f.PhaseSeconds[tracking.PhaseBacklog], f.PhaseSeconds[tracking.PhaseShaping], f.PhaseSeconds[tracking.PhaseBuild],
		f.PhaseSeconds[tracking.PhaseQA], f.PhaseSeconds[tracking.PhaseShip], f.PhaseSeconds[tracking.PhaseTAD])
	formatMonitorMetrics(out, name, f.TAD)
}

func formatMonitorMetrics(out *strings.Builder, name string, t tracking.MonitorMetrics) {
	fmt.Fprintf(out, "%s TAD: %d/%d due windows covered. %d setup gaps, %d windows with uncertain eligibility.\n",
		name, t.Covered, t.Due, t.SetupGapWindows, t.UnknownWindowEligibility)
	fmt.Fprintf(out, "  Passed %d, defect %d, partial %d, inconclusive %d, historical %d, process uncertain %d.\n",
		t.Results[tracking.TADPassed], t.Results[tracking.TADDefect], t.Results[tracking.TADPartial],
		t.Results[tracking.TADInconclusive], t.Results[tracking.TADHistorical], t.Results[tracking.TADUncertain])
	fmt.Fprintf(out, "Production defects: %d. Verified recovery: %s.\n", t.ProductionDefects, formatMetricDuration(t.VerifiedRecovery))
}

func formatMetricDuration(d tracking.DurationMetrics) string {
	if d.Samples == 0 {
		return fmt.Sprintf("no measured durations (%d unknown)", d.Unknown)
	}
	return fmt.Sprintf("%.3fs mean (%d measured, %d unknown)", d.TotalSeconds/float64(d.Samples), d.Samples, d.Unknown)
}

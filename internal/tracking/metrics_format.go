package tracking

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/flow"
)

func FormatMetrics(r MetricsReport) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Metrics for %s\nWindow [%s, %s), evidence as of %s\nEvidence watermark %d of %d\n",
		r.ProjectID, r.From.Format(time.RFC3339Nano), r.To.Format(time.RFC3339Nano), r.AsOf.Format(time.RFC3339Nano),
		r.EvidenceWatermark, r.SourceWatermark)
	if !r.CaughtUp {
		out.WriteString("Metrics evidence is catching up. Repeat the query for a complete result.\n")
		return out.String()
	}
	formatMetricValues(&out, r.MetricsValues)
	return out.String()
}

func formatMetricValues(out *strings.Builder, r *MetricsValues) {
	if r.HistoricalMetrics != nil {
		formatHistoricalMetrics(out, r.HistoricalMetrics)
		return
	}
	fmt.Fprintf(out, "Lead time to %s: %s.\n", r.DonePhase, FormatMetricDuration(r.LeadTime))
	for _, phase := range r.Phases {
		fmt.Fprintf(out, "%s: %.3fs total, %d exits, %d queued at end, %d autopilot runs, %d autopilot failures.\n",
			phase.Phase, phase.Seconds, phase.Throughput, phase.QueuedAtEnd, phase.AutopilotRuns, phase.AutopilotFailures)
		fmt.Fprintln(out, "  "+FormatStatusSeconds(phase.StatusSeconds))
	}
	fmt.Fprintf(out, "History gaps: %d workflow histories, %d imported task origins.\n", r.HistoryGaps, r.ImportedTasks)
}

func FormatStatusSeconds(seconds map[Status]float64) string {
	parts := make([]string, 0, max(len(metricStatuses), len(seconds)))
	for _, status := range metricStatuses {
		parts = append(parts, fmt.Sprintf("%s %.3fs", status, seconds[status]))
	}
	for _, status := range slices.Sorted(maps.Keys(seconds)) {
		if !flow.ValidStatus(string(status)) {
			parts = append(parts, fmt.Sprintf("%s %.3fs", status, seconds[status]))
		}
	}
	return strings.Join(parts, "  ")
}

func formatHistoricalMetrics(out *strings.Builder, r *HistoricalMetrics) {
	formatFlowMetrics(out, "Implementation", r.Implementation)
	formatFlowMetrics(out, "Aggregate parents", r.AggregateParents)
	formatFlowMetrics(out, "External PR reviews", r.ExternalPRReviews)
	if t := r.Throughput; t != nil {
		i := t.Implementation
		out.WriteString("Throughput, implementation tasks by interval end (not applicable to aggregate parents or external PR reviews):\n")
		formatInterval(out, "Ready to build → PR open", i.ReadyToPROpen)
		formatInterval(out, "PR open → merged", i.PROpenToMerged.IntervalMetrics)
		fmt.Fprintf(out, "    Merge time: %d from GitHub merged_at, %d first observed by Shipit.\n",
			i.PROpenToMerged.ProviderMergeTime, i.PROpenToMerged.ObservedMergeTime)
	}
	d, h := r.Deployments, r.History
	fmt.Fprintf(out, "Deployments: %d with actual time. %d first confirmed (%d without actual timing).\n",
		d.Actual, d.FirstObserved, d.ObservedWithoutActual)
	formatMonitorMetrics(out, "Project", r.Monitoring)
	formatMonitorMetrics(out, "Unclassified", r.UnclassifiedTAD)
	fmt.Fprintf(out, "History gaps: %d imported task origins, %d workflow histories, %d legacy aggregate receipts.\n",
		h.ImportedTasks, h.WorkflowGaps, h.LegacyAggregateReceipts)
}

func formatFlowMetrics(out *strings.Builder, name string, f FlowMetrics) {
	fmt.Fprintf(out, "%s: %d delivered (%d actual, %d confirmed). %d WIP at window end, %.3f WIP task-seconds.\n",
		name, f.Delivered, f.ActualDeliveryTime, f.ConfirmationTime, f.WIPAtEnd, f.WIPTaskSeconds)
	fmt.Fprintf(out, "  Lead time: %s. Build cycle: %s.\n", FormatMetricDuration(f.LeadTime), FormatMetricDuration(f.BuildCycle))
	fmt.Fprintf(out, "  Queue %.3fs, user wait %.3fs, blocked %.3fs. Rework: %d repair, %d return to shaping, %d retry QA.\n",
		f.QueueSeconds, f.UserWaitSeconds, f.BlockedSeconds, f.Rework[Repair], f.Rework[ReturnToShaping], f.Rework[RetryQA])
	fmt.Fprintf(out, "  Phase seconds: backlog %.3f, shaping %.3f, build %.3f, QA %.3f, ship %.3f, TAD %.3f.\n",
		f.PhaseSeconds[PhaseBacklog], f.PhaseSeconds[PhaseShaping], f.PhaseSeconds[PhaseBuild],
		f.PhaseSeconds[PhaseQA], f.PhaseSeconds[PhaseShip], f.PhaseSeconds[PhaseTAD])
	formatMonitorMetrics(out, name, f.TAD)
}

func formatMonitorMetrics(out *strings.Builder, name string, t MonitorMetrics) {
	fmt.Fprintf(out, "%s TAD: %d/%d due windows covered. %d setup gaps, %d windows with uncertain eligibility.\n",
		name, t.Covered, t.Due, t.SetupGapWindows, t.UnknownWindowEligibility)
	fmt.Fprintf(out, "  Passed %d, defect %d, partial %d, inconclusive %d, historical %d, process uncertain %d.\n",
		t.Results["passed"], t.Results["confirmed_defect"], t.Results["partial"],
		t.Results["inconclusive"], t.Results["historical"], t.Results["process_uncertain"])
	fmt.Fprintf(out, "Production defects: %d. Verified recovery: %s.\n", t.ProductionDefects, FormatMetricDuration(t.VerifiedRecovery))
}

func formatInterval(out *strings.Builder, name string, i IntervalMetrics) {
	fmt.Fprintf(out, "  %s: n %d (%d unknown). avg %s, p75 %s, p90 %s, p95 %s, p99 %s.\n", name, i.Samples, i.Unknown,
		FormatThroughputDuration(i.AvgSeconds), FormatThroughputDuration(i.P75Seconds), FormatThroughputDuration(i.P90Seconds),
		FormatThroughputDuration(i.P95Seconds), FormatThroughputDuration(i.P99Seconds))
}

func FormatMetricDuration(d DurationMetrics) string {
	if d.Samples == 0 {
		return fmt.Sprintf("no measured durations (%d unknown)", d.Unknown)
	}
	return fmt.Sprintf("%.3fs mean (%d measured, %d unknown)", d.TotalSeconds/float64(d.Samples), d.Samples, d.Unknown)
}

// FormatDailyReport renders a bounded view of the accepted metrics populations.
// An empty or lagging window has explanatory text and no aggregate values.
func FormatDailyReport(report DailyReport) string {
	var out strings.Builder
	period := "complete calendar day"
	if !report.CompleteDay {
		period = "partial calendar day"
	}
	fmt.Fprintf(&out, "Daily report for %s (%s, %s)\n", report.Date, report.Timezone, period)
	metrics := report.Metrics
	switch {
	case metrics == nil:
		out.WriteString("No time has elapsed in this local day.\n")
	case !metrics.CaughtUp:
		out.WriteString("The metrics are catching up. Repeat the report to see the values.\n")
	default:
		fmt.Fprintf(&out, "Window %s to %s. Evidence as of %s.\n",
			metrics.From.Format(time.RFC3339Nano), metrics.To.Format(time.RFC3339Nano), metrics.AsOf.Format(time.RFC3339Nano))
		formatMetricValues(&out, metrics.MetricsValues)
	}
	return out.String()
}

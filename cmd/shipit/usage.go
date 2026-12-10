package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/usage"
)

// overviewTokenWindow is the overview's token window.
const overviewTokenWindow = 30 * 24 * time.Hour

// usageReader joins the token usage in the project's managed run output,
// which the daemon reads, with the task-attributed harness transcripts of
// the project's worktrees, which this process reads without writing.
type usageReader struct {
	client  daemon.Client
	sources []conversations.UsageSource
}

func newUsageReader(client daemon.Client, getenv func(string) string) usageReader {
	claude, codex := harnessStores(getenv)
	return usageReader{client: client, sources: []conversations.UsageSource{claude, codex}}
}

// report builds the project's token usage in [from, to) and the account's
// quota windows at now. A project without a registered repository, or
// stores that cannot be read, contribute no transcripts.
func (r usageReader) report(ctx context.Context, owner project.ID, from, to, now time.Time) (usage.Report, error) {
	runs, err := r.client.QueryRunUsage(ctx, daemon.UsageRunsQuery{ProjectID: owner, From: from, To: to})
	if err != nil {
		return usage.Report{}, err
	}
	in := usage.Input{From: from, To: to, Now: now, Records: runs.Records, Observations: runs.Observations, Sources: runs.Stats}
	if dirs, err := projectDirs(ctx, r.client, owner); err == nil {
		files, _ := conversations.ReadUsage(ctx, r.sources, conversations.UsageQuery{Dirs: dirs, From: from})
		in.Records = append(in.Records, files.Records...)
		in.Observations = append(in.Observations, files.Observations...)
		in.Sources.Add(files.Stats)
	}
	return usage.Build(in), nil
}

// overview is the overview's 30-day report.
func (r usageReader) overview(ctx context.Context, owner project.ID, now time.Time) (usage.Report, error) {
	return r.report(ctx, owner, now.Add(-overviewTokenWindow), now, now)
}

// metricsResult is shipit metrics: the persisted metrics, the project's
// token usage over the same window and the account's quota now.
type metricsResult struct {
	tracking.MetricsReport
	Tokens usage.Tokens      `json:"tokens"`
	Quota  usage.QuotaReport `json:"quota"`
}

func formatMetricsResult(r metricsResult) string {
	var out strings.Builder
	out.WriteString(tracking.FormatMetrics(r.MetricsReport))
	t := r.Tokens
	fmt.Fprintf(&out, "Tokens, task-attributed harness use: %s total (%d in, %d out, %d cache reads).\n",
		usage.FormatCount(t.Sum), t.Input, t.Output, t.CacheRead)
	for _, v := range t.Vendors {
		fmt.Fprintf(&out, "  %s: %d total, %d in, %d out, %d cache reads, %s share.\n",
			v.Name, v.Sum, v.Input, v.Output, v.CacheRead, usage.Share(v.Sum, t.Sum))
		for _, m := range v.Models {
			fmt.Fprintf(&out, "    %s: %d total, %d in, %d out, %d cache reads.\n", m.Name, m.Sum, m.Input, m.Output, m.CacheRead)
		}
	}
	s := t.Sources
	fmt.Fprintf(&out, "  Sources: %d runs, %d transcripts, %d records, %d duplicates. Skipped %d malformed lines, %d oversized lines, %d files.",
		s.Runs, s.Files, s.Records, s.Duplicates, s.Malformed, s.Oversized, s.Skipped)
	if s.Truncated {
		out.WriteString(" A read bound was reached; the totals are partial.")
	}
	out.WriteString("\n")
	fmt.Fprintf(&out, "Quota, account-wide, as of %s:\n", r.Quota.AsOf.Format(time.RFC3339))
	for _, h := range r.Quota.Harnesses {
		for _, w := range h.Windows {
			fmt.Fprintf(&out, "  %s %s: %s\n", usage.HarnessName(h.Harness), w.Window, formatQuotaWindow(w))
		}
	}
	return out.String()
}

func formatQuotaWindow(w usage.QuotaWindow) string {
	if w.UsedPercent == nil {
		return "unknown."
	}
	text := fmt.Sprintf("%s used, resets %s, observed %s", usage.FormatPercent(*w.UsedPercent),
		w.ResetsAt.Format(time.RFC3339), w.ObservedAt.Format(time.RFC3339))
	if w.State == usage.Stale {
		text += " (stale)"
	}
	return text + "."
}

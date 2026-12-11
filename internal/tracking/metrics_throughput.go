package tracking

import (
	"fmt"
	"time"
)

// ThroughputReport measures implementation tasks only. Aggregate parents
// publish no Build draft of their own and external PR reviews have no Shipit
// publication receipt, so neither interval applies to those populations.
// Each sample enters the window [From, To) at its interval's end.
type ThroughputReport struct {
	From           time.Time         `json:"from"`
	To             time.Time         `json:"to"`
	Implementation ThroughputMetrics `json:"implementation"`
}

type ThroughputMetrics struct {
	ReadyToPROpen  IntervalMetrics       `json:"ready_to_pr_open"`
	PROpenToMerged MergedIntervalMetrics `json:"pr_open_to_merged"`
}

// IntervalMetrics summarizes measured samples. Every figure is null when no
// sample was measured. Percentiles use the nearest rank.
type IntervalMetrics struct {
	Samples    uint64   `json:"samples"`
	Unknown    uint64   `json:"unknown"`
	AvgSeconds *float64 `json:"avg_seconds"`
	P75Seconds *float64 `json:"p75_seconds"`
	P90Seconds *float64 `json:"p90_seconds"`
	P95Seconds *float64 `json:"p95_seconds"`
	P99Seconds *float64 `json:"p99_seconds"`
}

// MergedIntervalMetrics also counts, over measured and unknown samples, which
// evidence supplied the merge end: GitHub's merged_at or Shipit's first
// observation of the merge.
type MergedIntervalMetrics struct {
	IntervalMetrics
	ProviderMergeTime uint64 `json:"provider_merge_time"`
	ObservedMergeTime uint64 `json:"observed_merge_time"`
}

// FormatThroughputDuration prints whole seconds in at most two units, largest
// first: 45s, 52m, 1h52m or 1d02h. A missing figure prints as an em dash.
func FormatThroughputDuration(seconds *float64) string {
	if seconds == nil {
		return "—"
	}
	s := int64(*seconds)
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 86400:
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	default:
		return fmt.Sprintf("%dd%02dh", s/86400, s%86400/3600)
	}
}

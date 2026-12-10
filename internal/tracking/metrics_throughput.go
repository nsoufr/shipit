package tracking

import (
	"context"
	"fmt"
	"slices"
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

// metricPublication is a ready Build run's own draft-PR receipt. A receipt
// recorded before Task 47 has no recorded time.
type metricPublication struct {
	Task TaskID    `json:"task_id"`
	Pull string    `json:"pull"`
	At   time.Time `json:"recorded_at,omitzero"`
}

// metricMerge is the task's terminal GitHub merge observation.
type metricMerge struct {
	Task       TaskID    `json:"task_id"`
	Pull       string    `json:"pull"`
	MergedAt   time.Time `json:"merged_at,omitzero"`
	ObservedAt time.Time `json:"observed_at"`
}

// publish keeps the first receipt of each PR and the task's latest PR.
func (m *metricReplay) publish(p metricPublication) {
	pulls := m.published[p.Task]
	if pulls == nil {
		pulls = make(map[string]metricPublication)
		m.published[p.Task] = pulls
	}
	if _, seen := pulls[p.Pull]; !seen {
		pulls[p.Pull] = p
	}
	m.latestPull[p.Task] = p.Pull
}

type intervalSamples struct {
	seconds []float64
	unknown uint64
}

func (s *intervalSamples) record(from, to time.Time) {
	if from.IsZero() || to.IsZero() || to.Before(from) {
		s.unknown++
		return
	}
	s.seconds = append(s.seconds, to.Sub(from).Seconds())
}

func (s intervalSamples) metrics() IntervalMetrics {
	result := IntervalMetrics{Samples: uint64(len(s.seconds)), Unknown: s.unknown}
	if len(s.seconds) == 0 {
		return result
	}
	slices.Sort(s.seconds)
	var total float64
	for _, v := range s.seconds {
		total += v
	}
	rank := func(p int) *float64 {
		value := s.seconds[(p*len(s.seconds)+99)/100-1]
		return &value
	}
	avg := total / float64(len(s.seconds))
	result.AvgSeconds = &avg
	result.P75Seconds, result.P90Seconds, result.P95Seconds, result.P99Seconds = rank(75), rank(90), rank(95), rank(99)
	return result
}

// finishThroughput counts one sample per implementation task and interval.
// The counted PR is the one whose merge the task observed, else the task's
// latest published PR, measured from that PR's first publication receipt.
func (m *metricReplay) finishThroughput(ctx context.Context) error {
	window := m.throughput
	if window == nil {
		return ctx.Err()
	}
	ids := make(map[TaskID]struct{}, len(m.latestPull)+len(m.merges))
	for id := range m.latestPull {
		ids[id] = struct{}{}
	}
	for id := range m.merges {
		ids[id] = struct{}{}
	}
	var open, merged intervalSamples
	var provider, observed uint64
	for id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		var build time.Time
		if t := m.tasks[id]; t != nil {
			if t.external || t.children > 0 {
				continue
			}
			if !t.gap {
				build = t.build
			}
		}
		merge, isMerged := m.merges[id]
		pull := m.latestPull[id]
		end := merge.MergedAt
		if isMerged {
			pull = merge.Pull
			if end.IsZero() {
				end = merge.ObservedAt
			}
		}
		receipt := m.published[id][pull]
		switch {
		case !receipt.At.IsZero():
			if window.contains(receipt.At) {
				open.record(build, receipt.At)
			}
		case isMerged && window.contains(end):
			// The merged PR has no timed receipt, so its opening is unknown.
			open.unknown++
		}
		if !isMerged || !window.contains(end) {
			continue
		}
		start := receipt.At
		if merge.MergedAt.IsZero() {
			observed++
		} else {
			provider++
			if merge.MergedAt.After(merge.ObservedAt) {
				// GitHub reports a merge after Shipit first observed it.
				start = time.Time{}
			}
		}
		merged.record(start, end)
	}
	m.values.Throughput = &ThroughputReport{From: window.From, To: window.To, Implementation: ThroughputMetrics{
		ReadyToPROpen: open.metrics(),
		PROpenToMerged: MergedIntervalMetrics{IntervalMetrics: merged.metrics(),
			ProviderMergeTime: provider, ObservedMergeTime: observed},
	}}
	return nil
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

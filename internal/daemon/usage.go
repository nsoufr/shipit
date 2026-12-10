package daemon

import (
	"context"
	"io"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/usage"
)

const usageRunsMethod = "usage.runs"

const (
	// usageRunsBudget bounds one request's artifact reads.
	usageRunsBudget = 1500 * time.Millisecond
	maxUsageWindow  = 366 * 24 * time.Hour
)

// maxUsageRuns and maxUsageRecords bound one reply. They are variables
// only so tests can lower them.
var (
	maxUsageRuns    = 200
	maxUsageRecords = 8000
)

// UsageRunsQuery asks for the token usage and rate-limit reports in the
// stdout of the project's managed runs that finished in [From, To).
type UsageRunsQuery struct {
	ProjectID project.ID `json:"project_id"`
	From      time.Time  `json:"from"`
	To        time.Time  `json:"to"`
}

func (q UsageRunsQuery) Valid() bool {
	return q.ProjectID.Valid() && q.From.Before(q.To) && q.To.Sub(q.From) <= maxUsageWindow
}

func dispatchUsageRuns(ctx context.Context, local *tracking.Local, dataDir string, req request) (any, errorCode) {
	ctx, cancel := context.WithTimeout(ctx, usageRunsBudget)
	defer cancel()
	return track(ctx, req.Params, func(q UsageRunsQuery) (usage.RunOutput, error) {
		if !q.Valid() {
			return usage.RunOutput{}, tracking.ErrInvalid
		}
		return readRunUsage(ctx, local, dataDir, q)
	})
}

// readRunUsage parses the recorded stdout of the newest matching runs
// within the request's budget. It reads only; an unreadable artifact is
// skipped and counted.
func readRunUsage(ctx context.Context, local *tracking.Local, dataDir string, q UsageRunsQuery) (usage.RunOutput, error) {
	outputs, truncated, err := local.HarnessStdouts(ctx, q.ProjectID, q.From, q.To)
	if err != nil {
		return usage.RunOutput{}, err
	}
	artifacts, err := tracking.OpenArtifacts(local, dataDir)
	if err != nil {
		return usage.RunOutput{}, err
	}
	result := usage.RunOutput{Records: []usage.Record{}, Observations: []usage.Observation{}, Stats: usage.Stats{Truncated: truncated}}
	latest := map[string]usage.Observation{}
	for i, output := range outputs {
		if i == maxUsageRuns || ctx.Err() != nil {
			result.Stats.Truncated = true
			break
		}
		data, err := readStdout(ctx, artifacts, q.ProjectID, output)
		if err != nil {
			result.Stats.Skipped++
			continue
		}
		run := usage.ParseRunOutput(output.Adapter, data, output.FinishedAt)
		run.Stats.Records = 0
		result.Stats.Add(run.Stats)
		// Within a run, every report has the run's finish time and a later
		// line is a later report.
		for _, o := range run.Observations {
			key := o.Harness + "\x00" + o.Window
			if kept, seen := latest[key]; !seen || !o.At.Before(kept.At) {
				latest[key] = o
			}
		}
		for _, r := range run.Records {
			if len(result.Records) == maxUsageRecords {
				result.Stats.Truncated = true
				break
			}
			result.Records = append(result.Records, r)
		}
	}
	for _, o := range latest {
		result.Observations = append(result.Observations, o)
	}
	result.Stats.Records = len(result.Records)
	return result, nil
}

func readStdout(ctx context.Context, artifacts *tracking.Artifacts, owner project.ID, output tracking.HarnessStdout) ([]byte, error) {
	body, err := artifacts.OpenArtifactContentContext(ctx, owner, output.TaskID, output.Artifact.ID, output.Artifact.Version)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(io.LimitReader(body, harness.MaxCaptureBytes))
}

// QueryRunUsage reads the usage in the project's managed run output through
// the daemon, which owns the records and artifacts.
func (c Client) QueryRunUsage(ctx context.Context, q UsageRunsQuery) (usage.RunOutput, error) {
	if !q.Valid() {
		return usage.RunOutput{}, tracking.ErrInvalid
	}
	q.From, q.To = q.From.UTC(), q.To.UTC()
	return callTracking(ctx, c, usageRunsMethod, q, validRunOutput, false)
}

// validRunOutput checks a reply before the overview or CLI uses it.
func validRunOutput(r usage.RunOutput) bool {
	if r.Records == nil || r.Observations == nil || len(r.Records) > maxUsageRecords || r.Stats.Records != len(r.Records) ||
		r.Stats.Runs < 0 || r.Stats.Duplicates < 0 || r.Stats.Malformed < 0 || r.Stats.Oversized < 0 || r.Stats.Skipped < 0 || r.Stats.Files != 0 {
		return false
	}
	for _, record := range r.Records {
		if !record.Valid() {
			return false
		}
	}
	for _, o := range r.Observations {
		if !o.Valid() {
			return false
		}
	}
	return true
}

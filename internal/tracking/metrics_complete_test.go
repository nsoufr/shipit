package tracking

import (
	"path/filepath"
	"testing"
	"time"
)

// Completing outside Shipit ends the measured workflow interval without a
// delivery, deployment, lead time, Build cycle or throughput sample.
// Reopening it is rework.
func TestMetricsExcludeCompletedOutside(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "history.db"))
	now := fixtureTime
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)
	task := createTask(t, local, owner)
	at := func(hour int) time.Time { return fixtureTime.Add(time.Duration(hour) * time.Hour) }
	step := func(hour int, action WorkflowStep) {
		t.Helper()
		now = at(hour)
		task = advance(t, local, task, action, task.PR)
	}
	step(1, QueueShaping)
	step(2, StartShaping)
	step(3, AwaitShapingDecision)
	artifacts, err := OpenArtifacts(local, t.TempDir())
	require(t, err)
	plan := planArtifact(t, artifacts, task)
	now = at(4)
	task, _ = decide(t, local, task, Release, plan)
	step(5, StartBuild)
	step(6, ReportBuildFailure)
	now = at(7)
	task, _ = complete(t, local, task, plan)

	now = at(12)
	value, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: at(1), To: at(10)})
	require(t, err)
	flow := value.Implementation
	assertEqual(t, flow.Delivered, uint64(0))
	assertEqual(t, flow.LeadTime, DurationMetrics{})
	assertEqual(t, flow.BuildCycle, DurationMetrics{})
	assertEqual(t, value.Deployments, DeployMetrics{})
	assertEqual(t, flow.WIPAtEnd, uint64(0))
	assertEqual(t, flow.WIPTaskSeconds, 6*3600.0)
	assertEqual(t, flow.PhaseSeconds, map[Phase]float64{PhaseShaping: 3 * 3600, PhaseBuild: 3 * 3600})
	assertEqual(t, len(flow.Rework), 0)
	assertEqual(t, value.Throughput.Implementation.ReadyToPROpen.Samples, uint64(0))
	assertEqual(t, value.History.WorkflowGaps, uint64(0))

	now = at(13)
	decide(t, local, task, ReturnToShaping, plan)
	now = at(15)
	reopened, err := local.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: at(1), To: at(15)})
	require(t, err)
	assertEqual(t, reopened.Implementation.Rework, map[DecisionAction]uint64{ReturnToShaping: 1})
	assertEqual(t, reopened.Implementation.WIPAtEnd, uint64(1))
	assertEqual(t, reopened.Implementation.PhaseSeconds, map[Phase]float64{PhaseShaping: 5 * 3600, PhaseBuild: 3 * 3600})
}

package daemon

import (
	"math"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

func externalQueuedTask(revision, decisions uint64) tracking.Task {
	task := baseWorkflowTask()
	task.ExternalReview, task.Plan = true, tracking.PlanVersion{}
	task.Revision, task.DecisionVersion = revision, decisions
	return task
}

func TestWorkflowReceiptContentBudget(t *testing.T) {
	const retries = math.MaxUint64/3 - 1
	for _, tc := range []struct {
		name             string
		source, earliest uint64
		decisions        uint64
		step             tracking.WorkflowStep
		changed          bool
	}{
		{"same head at creation", 1, 1, 0, "", false},
		{"same head after an edit", 2, 1, 0, "", false},
		{"changed head at creation", 1, 1, 0, "", true},
		{"changed head after an edit", 2, 1, 0, "", true},
		{"QA start at creation", 1, 1, 0, tracking.StartQA, true},
		{"QA start after an edit", 2, 1, 0, tracking.StartQA, true},
		{"large count with tight budget", math.MaxUint64 - 2, math.MaxUint64 - 2, retries, tracking.StartQA, true},
		{"large count with spare revision", math.MaxUint64 - 1, math.MaxUint64 - 2, retries, tracking.StartQA, true},
		{"last change", math.MaxUint64 - 1, 1, 0, "", true},
		{"exhausted same head", math.MaxUint64, 1, 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, edited := range []bool{false, true} {
				task := externalQueuedTask(tc.source, tc.decisions)
				if tc.changed {
					task.Revision++
				}
				if edited {
					// Clearing a nonempty report is also an edit.
					task.Description = ""
				}
				valid := tc.source != math.MaxUint64 && (!edited || tc.source > tc.earliest)
				if tc.step != "" {
					task.Status = tracking.StatusRunning
					workflowReply(t, workflowStep, task, valid, true, func(c Client) (tracking.Task, error) {
						return c.TransitionTask(t.Context(), projectOne, task.ID, tc.source, tc.step, task.Plan, task.PR)
					})
				} else {
					workflowReply(t, prObserve, task, valid, true, func(c Client) (tracking.Task, error) {
						return c.UpdatePRRevision(t.Context(), projectOne, task.ID, tc.source, task.PR)
					})
				}
			}
		})
	}
}

func TestDecisionReceiptContentBudget(t *testing.T) {
	for _, reviewed := range []uint64{4, 5} {
		d := releaseDecision()
		d.ReviewedRevision = reviewed
		task := baseWorkflowTask()
		task.Phase, task.PR = tracking.PhaseBuild, tracking.PRRevision{}
		task.Revision, task.BuildDecisionVersion = reviewed+1, d.Version
		task.Description = "Edited"
		workflowReply(t, decisionRecord, DecisionReceipt{Task: task, Decision: d}, reviewed == 5, true,
			func(c Client) (DecisionReceipt, error) {
				return c.RecordHumanDecision(t.Context(), projectOne, d.TaskID, d.ReviewedRevision,
					tracking.DecisionInput{Action: d.Action, Actor: d.Actor, Plan: d.Plan})
			})
		// A standalone history row carries no task text.
		workflowReply(t, decisionGet, d, true, false, func(c Client) (tracking.HumanDecision, error) {
			return c.GetTaskDecision(t.Context(), projectOne, d.TaskID, d.Version)
		})
	}
}

func TestWorkflowReceiptCreationTimes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		updated time.Time
		valid   bool
	}{
		{"same instant with non-UTC offset", workflowTime.In(time.FixedZone("UTC+2", 2*60*60)), true},
		{"different instant", workflowTime.Add(time.Nanosecond), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := externalQueuedTask(1, 0)
			task.UpdatedAt = tc.updated
			workflowReply(t, externalReviewCreate, task, tc.valid, true, func(c Client) (tracking.Task, error) {
				return c.CreateExternalReview(t.Context(), projectOne,
					tracking.NewTask{Title: task.Title, OriginalReport: task.OriginalReport}, task.PR)
			})
			for _, revision := range []uint64{1, 2} {
				task.Revision = revision
				workflowReply(t, prObserve, task, tc.valid || revision > 1, true, func(c Client) (tracking.Task, error) {
					return c.UpdatePRRevision(t.Context(), projectOne, task.ID, revision, task.PR)
				})
			}
		})
	}
}

func TestWorkflowReceiptCausality(t *testing.T) {
	const lastRetry = math.MaxUint64/3 - 1
	const oddBuildCount, evenBuildCount = math.MaxUint64/2 - 2, math.MaxUint64/2 - 3
	for _, tc := range []struct {
		name       string
		external   bool
		phase      tracking.Phase
		status     tracking.Status
		version    uint64
		authorized bool
		linked     bool
		step       tracking.WorkflowStep
		changed    bool
		earliest   uint64
	}{
		{"external QA pass", true, tracking.PhaseShip, tracking.StatusWaitingForUser, 0, false, true, tracking.ReportQAPass, true, 2},
		{"unchanged Ship", true, tracking.PhaseShip, tracking.StatusWaitingForUser, 0, false, true, "", false, 3},
		{"Build after release", false, tracking.PhaseBuild, tracking.StatusRunning, 1, true, false, tracking.StartBuild, true, 5},
		{"Build failure can link", false, tracking.PhaseBuild, tracking.StatusFailed, 1, false, true, tracking.ReportBuildFailure, true, 6},
		{"Build after linked repair", false, tracking.PhaseBuild, tracking.StatusRunning, 2, true, true, tracking.StartBuild, true, 8},
		{"linked Build same head", false, tracking.PhaseBuild, tracking.StatusRunning, 2, true, true, "", false, 9},
		{"changed head clears queued authority", false, tracking.PhaseBuild, tracking.StatusQueued, 2, false, true, "", true, 8},
		{"linked Shaping stays queued after head change", false, tracking.PhaseShaping, tracking.StatusQueued, 2, false, true, "", true, 8},
		{"huge retry count", true, tracking.PhaseQA, tracking.StatusRunning, lastRetry, false, true, tracking.StartQA, true, math.MaxUint64 - 2},
		// A stop is reversible: stop, complete and return to shaping each take
		// one revision, and from a stopped Backlog task return to shaping reaches
		// Shaping waiting for the user. Every decision before the release costs
		// one revision whatever the parity.
		{"huge odd Build count", false, tracking.PhaseBuild, tracking.StatusRunning, oddBuildCount, true, false, tracking.StartBuild, true, oddBuildCount + 1},
		{"huge even Build count", false, tracking.PhaseBuild, tracking.StatusRunning, evenBuildCount, true, false, tracking.StartBuild, true, evenBuildCount + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, rev := range []uint64{tc.earliest - 1, tc.earliest, math.MaxUint64 - 1} {
				task := baseWorkflowTask()
				task.Phase, task.Status, task.DecisionVersion, task.ExternalReview = tc.phase, tc.status, tc.version, tc.external
				task.Revision = rev
				if tc.changed {
					task.Revision++
				}
				if tc.external || tc.phase == tracking.PhaseShaping {
					task.Plan = tracking.PlanVersion{}
				}
				if !tc.linked {
					task.PR = tracking.PRRevision{}
				}
				if tc.authorized {
					task.BuildDecisionVersion = tc.version
				}
				if tc.step != "" {
					workflowReply(t, workflowStep, task, rev >= tc.earliest, true, func(c Client) (tracking.Task, error) {
						return c.TransitionTask(t.Context(), projectOne, task.ID, rev, tc.step, task.Plan, task.PR)
					})
				} else {
					workflowReply(t, prObserve, task, rev >= tc.earliest, true, func(c Client) (tracking.Task, error) {
						return c.UpdatePRRevision(t.Context(), projectOne, task.ID, rev, task.PR)
					})
				}
			}
		})
	}
}

func TestDecisionReceiptCausality(t *testing.T) {
	const retry = math.MaxUint64/3 - 1
	for _, tc := range []struct {
		name            string
		action          tracking.DecisionAction
		version, review uint64
		external        bool
		phase           tracking.Phase
		plan, pr        bool
		read, write     bool
	}{
		{"early second repair", tracking.Repair, 2, 6, false, tracking.PhaseBuild, true, true, false, false},
		{"second repair", tracking.Repair, 2, 7, false, tracking.PhaseBuild, true, true, true, true},
		{"early linked third release", tracking.Release, 3, 9, false, tracking.PhaseBuild, true, true, false, false},
		{"linked third release", tracking.Release, 3, 10, false, tracking.PhaseBuild, true, true, true, true},
		{"early fourth Stop", tracking.Stop, 4, 3, false, tracking.PhaseBuild, true, false, false, false},
		{"fourth Stop", tracking.Stop, 4, 4, false, tracking.PhaseBuild, true, false, true, true},
		{"second Stop cannot be in Backlog", tracking.Stop, 2, 20, false, tracking.PhaseBacklog, false, false, false, false},
		{"valid Stop record with impossible Backlog receipt", tracking.Stop, 3, 20, false, tracking.PhaseBacklog, false, false, true, false},
		{"third Stop can follow withdrawal", tracking.Stop, 3, 20, false, tracking.PhaseShaping, false, false, true, true},
		{"second Stop with possible external origin only", tracking.Stop, 2, 20, false, tracking.PhaseShaping, false, true, true, false},
		{"large external Stop", tracking.Stop, retry + 1, math.MaxUint64 - 1, true, tracking.PhaseQA, false, true, true, true},
		{"large early external retry", tracking.RetryQA, retry, 3*retry - 1, true, tracking.PhaseQA, false, true, false, false},
		{"large external retry", tracking.RetryQA, retry, 3 * retry, true, tracking.PhaseQA, false, true, true, true},
		{"impossible ordinal saturates revision cost", tracking.RetryQA, math.MaxUint64 - 1, math.MaxUint64 - 1, true, tracking.PhaseQA, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := releaseDecision()
			d.Action, d.Version, d.ReviewedRevision = tc.action, tc.version, tc.review
			if !tc.plan {
				d.Plan = tracking.PlanVersion{}
			}
			if tc.pr {
				d.PR = workflowPR
			}
			workflowReply(t, decisionGet, d, tc.read, false, func(c Client) (tracking.HumanDecision, error) {
				return c.GetTaskDecision(t.Context(), projectOne, d.TaskID, d.Version)
			})
			workflowDecisionPageReply(t, "opaque continuation", tc.read, d)
			task := baseWorkflowTask()
			task.Phase, task.Plan, task.PR, task.ExternalReview = tc.phase, d.Plan, d.PR, tc.external
			task.DecisionVersion, task.Revision = tc.version, tc.review+1
			switch tc.action {
			case tracking.Stop:
				task.Status, task.Stopped = tracking.StatusBlocked, true
			case tracking.Release, tracking.Repair:
				task.BuildDecisionVersion = tc.version
			}
			workflowReply(t, decisionRecord, DecisionReceipt{Task: task, Decision: d}, tc.write, true, func(c Client) (DecisionReceipt, error) {
				input := tracking.DecisionInput{Action: d.Action, Actor: d.Actor, Plan: d.Plan, PR: d.PR}
				return c.RecordHumanDecision(t.Context(), projectOne, d.TaskID, d.ReviewedRevision, input)
			})
		})
	}
}

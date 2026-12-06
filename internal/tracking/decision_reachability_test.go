package tracking

import "testing"

func TestDecisionSuccessorRequiresAdvancingUnstoppedHistory(t *testing.T) {
	local, _, _, owner, _ := workflowFixture(t)
	pr := PRRevision{Identity: "repo#27", Revision: "head"}
	task, err := local.CreateExternalReview(owner, NewTask{Title: "Contribution"}, pr)
	require(t, err)
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAFindings, pr)
	task, first := decide(t, local, task, RetryQA, PlanVersion{})
	task = advance(t, local, task, StartQA, pr)
	task = advance(t, local, task, ReportQAFindings, pr)
	_, second := decide(t, local, task, RetryQA, PlanVersion{})
	assertEqual(t, second.ReachableAfter(first), true)

	for _, tc := range []struct {
		name             string
		action           DecisionAction
		reviewedRevision uint64
	}{
		{"equal reviewed revision", RetryQA, second.ReviewedRevision},
		{"reversed reviewed revision", RetryQA, second.ReviewedRevision + 1},
		{"stopped predecessor", Stop, first.ReviewedRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := first
			previous.Action, previous.ReviewedRevision = tc.action, tc.reviewedRevision
			assertEqual(t, previous.Valid(), true)
			assertEqual(t, second.ReachableAfter(previous), false)
		})
	}
}

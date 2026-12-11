package tracking

import "cmp"

func (d HumanDecision) investigationRetry() RunID {
	return cmp.Or(d.InvestigationFailure, d.PriorInvestigationRetry)
}

// validDecisionSubjects checks the shape of a historical decision at rest.
func validDecisionSubjects(d HumanDecision) bool {
	hasPlan, hasPR := d.Plan != (PlanVersion{}), d.PR != (PRRevision{})
	switch d.Action {
	case Release, Repair:
		return hasPlan
	case RetryQA:
		return hasPR
	case ReturnToShaping:
		return d.InvestigationFailure != "" || d.Reopened || hasPlan
	default:
		return true
	}
}

// ReachableAfter checks the persisted predecessor of a carried decision.
// The retired state machine does not replay historical decisions.
func (d HumanDecision) ReachableAfter(previous HumanDecision) bool {
	return d.ReviewedRevision > previous.ReviewedRevision &&
		!d.RecordedAt.Before(previous.RecordedAt) &&
		d.PriorInvestigationRetry == previous.investigationRetry() &&
		d.SplitChild == previous.SplitChild && d.maintainsHandoff(previous)
}

func (d HumanDecision) matchesRecordedTime(task Task, claim Reservation) bool {
	resultRevision := d.ReviewedRevision + 1
	return !d.RecordedAt.Before(task.CreatedAt) && !d.RecordedAt.After(task.UpdatedAt) &&
		(task.Revision != resultRevision || d.RecordedAt.Equal(task.UpdatedAt)) &&
		(claim.TaskRevision < resultRevision || !claim.ReservedAt.Before(d.RecordedAt))
}

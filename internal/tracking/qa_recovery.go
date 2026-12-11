package tracking

import ()

// QABaseRecovery records the successful review baseline and re-observed
// upstream subject that required an explicit same-head QA retry.
type QABaseRecovery struct {
	Baseline QAStageRef    `json:"baseline"`
	Previous QAPullSubject `json:"previous"`
	Current  QAPullSubject `json:"current"`
}

func (p QABaseRecovery) valid(pr PRRevision) bool {
	return p.Baseline.valid() && p.Previous.valid() && p.Current.valid() &&
		p.Previous.revision() == pr && p.Previous.Pull == p.Current.Pull && p.Previous.ID == p.Current.ID &&
		p.Previous.Head == p.Current.Head && p.Previous.Base != p.Current.Base
}

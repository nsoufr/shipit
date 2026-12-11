package tracking

import (
	"encoding/json"
	"fmt"
	"slices"
)

// Specific decision refusals. Each keeps the conflict or transition class
// for callers that only distinguish those, so a genuine race still reports
// the generic conflict alone.
var (
	ErrDecisionRevision  = fmt.Errorf("%w: the task is at a different revision", ErrConflict)
	ErrDecisionStopped   = fmt.Errorf("%w: the task is stopped", ErrTransition)
	ErrDecisionState     = fmt.Errorf("%w: the task's phase and status do not allow the decision", ErrTransition)
	ErrDecisionPlan      = fmt.Errorf("%w: the plan subject is not the task's selected plan", ErrConflict)
	ErrDecisionPlanHead  = fmt.Errorf("%w: the plan version is not the artifact's current version", ErrConflict)
	ErrDecisionPR        = fmt.Errorf("%w: the PR subject is not the task's linked PR", ErrConflict)
	ErrDecisionClaim     = fmt.Errorf("%w: a run holds the task's execution claim", ErrConflict)
	ErrDecisionDelivered = fmt.Errorf("%w: the task is already delivered", ErrTransition)
	ErrDecisionChildren  = fmt.Errorf("%w: the task has children that are neither delivered nor completed", ErrTransition)
)

const maxDecisionNote = 4096

// decisionOrder is the order AllowedDecisions and the overview list them.
var decisionOrder = []DecisionAction{Release, Repair, RetryQA, ReturnToShaping, Stop, Complete}

// AllowedDecisions lists the decisions the task's current phase, status and
// flags allow, in the order the overview suggests them. Recording one also
// checks its subjects, the execution claim, delivery and children.
func AllowedDecisions(task Task) []DecisionAction {
	var allowed []DecisionAction
	for _, action := range decisionOrder {
		if checkDecisionState(task, action) == nil {
			allowed = append(allowed, action)
		}
	}
	return allowed
}

// CompletedOutside reports whether the user recorded that the task's work was
// done outside Shipit's workflow. Only a Complete decision reaches Ship/complete.
func (t Task) CompletedOutside() bool {
	return !t.FlowCard && t.Phase == PhaseShip && t.Status == StatusComplete
}

// halted reports whether the task takes no workflow steps until a decision
// reopens it.
func (t Task) halted() bool { return t.Stopped || t.CompletedOutside() }

// checkDecisionState is the subject-independent part of the decision
// matrix. Stopped and completed tasks only reopen or complete.
func checkDecisionState(task Task, action DecisionAction) error {
	switch {
	case task.FlowCard:
		return ErrDecisionState
	case task.Stopped:
		if action == Complete || action == ReturnToShaping && !task.ExternalReview {
			return nil
		}
		return ErrDecisionStopped
	case task.CompletedOutside():
		if action == ReturnToShaping && !task.ExternalReview {
			return nil
		}
		return ErrDecisionState
	}
	implementation := task.Phase == PhaseBuild || task.Phase == PhaseQA
	var allowed bool
	switch action {
	case Release:
		allowed = task.Phase == PhaseShaping && task.Status == StatusWaitingForUser
	case Repair:
		allowed = !task.ExternalReview && task.Status == StatusFailed && implementation
	case RetryQA:
		allowed = task.Phase == PhaseQA && task.Status == StatusFailed
	case ReturnToShaping:
		allowed = !task.ExternalReview && (implementation || task.Phase == PhaseShip ||
			task.Phase == PhaseShaping && task.Status == StatusFailed)
	case Stop:
		allowed = true
	case Complete:
		allowed = task.Status == StatusQueued || task.Status == StatusWaitingForUser || task.Status == StatusFailed
	}
	if !allowed {
		return ErrDecisionState
	}
	return nil
}

// validCompletion accepts a note and commit references only on Complete,
// which requires the note. References are 7 to 64 lowercase hexadecimal
// digits, unique and never verified.
func validCompletion(action DecisionAction, note string, commits CommitRefs) bool {
	if action != Complete {
		return note == "" && commits == (CommitRefs{})
	}
	if !validText(note, "") || len(note) > maxDecisionNote {
		return false
	}
	ended := false
	for i, ref := range commits {
		if ref == "" {
			ended = true
			continue
		}
		if ended || !validCommitRef(ref) || slices.Contains(commits[:i], ref) {
			return false
		}
	}
	return true
}

func validCommitRef(ref string) bool {
	if len(ref) < 7 || len(ref) > 64 {
		return false
	}
	for _, r := range ref {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// maxCommitRefs bounds the commit references of one Complete decision.
const maxCommitRefs = 8

// CommitRefs holds a Complete decision's commit references in order, padded
// with empty entries so decisions stay comparable. JSON carries only the
// references.
type CommitRefs [maxCommitRefs]string

// List returns the references without padding.
func (r CommitRefs) List() []string {
	var list []string
	for _, ref := range r {
		if ref != "" {
			list = append(list, ref)
		}
	}
	return list
}

// MarshalJSON writes the references as an array.
func (r CommitRefs) MarshalJSON() ([]byte, error) {
	list := r.List()
	if list == nil {
		list = []string{}
	}
	return json.Marshal(list)
}

// UnmarshalJSON reads at most maxCommitRefs nonempty references.
func (r *CommitRefs) UnmarshalJSON(data []byte) error {
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	if len(list) > maxCommitRefs || len(list) == 0 {
		return ErrInvalid
	}
	*r = CommitRefs{}
	for i, ref := range list {
		if ref == "" {
			return ErrInvalid
		}
		r[i] = ref
	}
	return nil
}

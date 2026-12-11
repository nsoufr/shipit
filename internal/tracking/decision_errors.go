package tracking

import (
	"encoding/json"
	"fmt"
	"slices"
)

var ErrDecisionRevision = fmt.Errorf("%w: the task is at a different revision", ErrConflict)

const maxDecisionNote = 4096

// CompletedOutside reports whether the user recorded that the task's work was
// done outside Shipit's workflow. Only a Complete decision reaches Ship/complete.
func (t Task) CompletedOutside() bool {
	return !t.FlowCard && t.Phase == PhaseShip && t.Status == StatusComplete
}

// halted reports whether the task takes no workflow steps until a decision
// reopens it.
func (t Task) halted() bool { return t.Stopped || t.CompletedOutside() }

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

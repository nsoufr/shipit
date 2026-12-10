package tracking

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// SplitOrigin preserves the human shaping context and immutable request for
// an independently releasable child, even if its live relationships change.
type SplitOrigin struct {
	ParentID       TaskID      `json:"parent_id"`
	ParentRevision uint64      `json:"parent_revision"`
	SharedPlan     PlanVersion `json:"shared_plan"`
	Title          string      `json:"title"`
	Actor          string      `json:"actor"`
}

func (s SplitOrigin) Valid() bool {
	return s.ParentID.Valid() && s.ParentRevision != 0 && s.SharedPlan != (PlanVersion{}) && s.SharedPlan.Valid() &&
		validText(s.Title, "") && validText(s.Actor, "")
}

func (t Task) validSplitOrigin() bool {
	return t.Split == (SplitOrigin{}) || t.Split.Valid() && t.Split.ParentID != t.ID && validText(t.OriginalReport, "") &&
		(t.Revision != 1 || t.Title == t.Split.Title)
}

type SplitInput struct {
	ChildID TaskID `json:"child_id"`
	Scope   string `json:"scope"`
	SplitOrigin
}

func (s SplitInput) Valid() bool {
	return s.ChildID.Valid() && s.ChildID != s.ParentID && validText(s.Scope, "") && s.SplitOrigin.Valid()
}

type SplitReceipt struct {
	Task     Task   `json:"task"`
	ParentID TaskID `json:"parent_id,omitempty"`
}

func splitNamespace(owner project.ID) string {
	return "tracking.splits." + string(owner)
}

func splitPublication(task Task) []byte {
	if task.Split == (SplitOrigin{}) {
		return nil
	}
	intent := SplitInput{ChildID: task.ID, Scope: task.OriginalReport, SplitOrigin: task.Split}
	row, _ := json.Marshal(intent)
	return row
}

// The split row is write-once and published with the task. A missing task or
// origin must not make a previously published split look like a legacy task.
func validateSplitPublication(db recordGetter, owner project.ID, id TaskID, task Task) error {
	raw, err := db.Get(splitNamespace(owner), string(id))
	expected := splitPublication(task)
	if err != nil || (raw == nil) != (expected == nil) || !bytes.Equal(raw, expected) {
		return cmp.Or(err, store.ErrCorrupt)
	}
	return nil
}

// SplitTask creates one human-shaped child and its parent link atomically.
// Only an explicit human decision on the child's own plan can release it.
func (l *Local) SplitTask(owner project.ID, input SplitInput) (SplitReceipt, error) {
	if !owner.Valid() || !input.Valid() {
		return SplitReceipt{}, ErrInvalid
	}
	var receipt SplitReceipt
	var graph taskGraph
	var conditions []store.Condition
	err := l.db.ReadRecords(func(view store.RecordView) error {
		child, _, err := readTask(view, owner, input.ChildID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		var rawGraph []byte
		graph, rawGraph, err = readTaskGraph(view, owner)
		if err != nil {
			return err
		}
		if child.ID != "" {
			if child.Split != input.SplitOrigin || child.OriginalReport != input.Scope {
				return ErrConflict
			}
			receipt = SplitReceipt{Task: child, ParentID: graph.Parents[child.ID]}
			return nil
		}
		parent, rawParent, err := readTask(view, owner, input.ParentID)
		if err != nil {
			return err
		}
		if parent.Revision != input.ParentRevision {
			return ErrConflict
		}
		if parent.ExternalReview || parent.Stopped || parent.Phase != PhaseShaping || parent.Status != StatusWaitingForUser {
			return cmp.Or(heldInvestigationClaim(view, parent), ErrTransition)
		}
		observed := eligibilityRecords{view: view}
		head, _, err := readArtifactHead(&observed, owner, parent.ID, input.SharedPlan.ArtifactID)
		if err != nil {
			return err
		}
		if head != input.SharedPlan.Version {
			return ErrConflict
		}
		if _, _, err := readArtifactVersion(&observed, owner, parent.ID, input.SharedPlan.ArtifactID, head); err != nil {
			return err
		}
		conditions = append(observed.conditions,
			store.Condition{Namespace: taskNamespace(owner), Key: string(parent.ID), Expected: rawParent},
			store.Condition{Namespace: taskNamespace(owner), Key: string(input.ChildID)},
			store.Condition{Namespace: splitNamespace(owner), Key: string(input.ChildID)},
			store.Condition{Namespace: relationshipNamespace, Key: string(owner), Expected: rawGraph})
		return nil
	})
	if err != nil || receipt.Task.ID != "" {
		return receipt, err
	}
	at := l.now().UTC()
	child := Task{
		ID: input.ChildID, ProjectID: owner, Title: input.Title, Description: input.Scope, OriginalReport: input.Scope,
		Priority: P4, Phase: PhaseShaping, Status: StatusWaitingForUser, Split: input.SplitOrigin,
		Revision: 1, CreatedAt: at, UpdatedAt: at,
	}
	graph.Parents[child.ID] = input.ParentID
	if err := graph.advanceReview(child.ID, input.ParentID); err != nil {
		return SplitReceipt{}, err
	}
	return l.commitSplit(child, graph, conditions)
}

func (l *Local) commitSplit(child Task, graph taskGraph, conditions []store.Condition) (SplitReceipt, error) {
	// The immutable split, task, and graph carry only JSON scalars and maps of IDs.
	taskRow, _ := json.Marshal(child)
	graphRow, _ := json.Marshal(graph)
	parent := child.Split.ParentID
	event := AuditEvent{Kind: "task.split_created", ProjectID: child.ProjectID, TaskID: child.ID,
		ParentID: parent, Revision: child.Revision, At: child.CreatedAt, Phase: child.Phase, Status: child.Status}
	err := commitTracking(l.db, conditions, []store.Change{
		{Namespace: taskNamespace(child.ProjectID), Key: string(child.ID), Value: taskRow},
		{Namespace: splitNamespace(child.ProjectID), Key: string(child.ID), Value: splitPublication(child)},
		{Namespace: relationshipNamespace, Key: string(child.ProjectID), Value: graphRow},
	}, event)
	if err != nil {
		return SplitReceipt{}, err
	}
	return SplitReceipt{Task: child, ParentID: parent}, nil
}

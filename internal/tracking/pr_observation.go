package tracking

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const (
	PRPending     PRLifecycle = "pending"
	PRClosed      PRLifecycle = "closed_unmerged"
	PRMerged      PRLifecycle = "merged"
	PRUnavailable PRLifecycle = "unavailable"

	prObservationNamespace   = "pr.github_observation"
	prAttemptSourceNamespace = "pr.attempt_source"
)

type PRLifecycle string

// PRMergeReceipt is confirmation from authenticated GitHub pull metadata.
// Provider time is optional, independently of Shipit's observation time.
type PRMergeReceipt struct {
	Revision   string    `json:"revision"`
	MergedAt   time.Time `json:"merged_at,omitzero"`
	ObservedAt time.Time `json:"observed_at"`
}

// PRObservation keeps the last distinct observation and any terminal merge
// receipt. The prior verified pull ID survives a provider outage.
type PRObservation struct {
	ProjectID         project.ID      `json:"project_id"`
	TaskID            TaskID          `json:"task_id"`
	Pull              scm.PullRequest `json:"pull"`
	PullID            int64           `json:"pull_id,omitempty"`
	State             PRLifecycle     `json:"state"`
	MergedHead        string          `json:"merged_head,omitempty"`
	Head              string          `json:"head,omitempty"`
	Base              string          `json:"base,omitempty"`
	ProviderUpdatedAt time.Time       `json:"provider_updated_at,omitzero"`
	ObservedAt        time.Time       `json:"observed_at"`
	Merge             PRMergeReceipt  `json:"merge,omitzero"`

	// DeferredHeadRevision identifies a closed head generation awaiting open review.
	DeferredHeadRevision uint64 `json:"deferred_head_revision,omitempty"`
}

func (o PRObservation) valid() bool {
	if !o.ProjectID.Valid() || !o.TaskID.Valid() || !o.Pull.Repository.ValidPublicationRepository() || o.Pull.Number <= 0 || o.ObservedAt.IsZero() || o.PullID < 0 ||
		o.Merge != (PRMergeReceipt{}) && (o.PullID == 0 || !validBuildOID(o.Merge.Revision) || o.Merge.ObservedAt.IsZero() ||
			o.State != PRMerged && o.State != PRUnavailable) {
		return false
	}
	// A changed closed head can fence an attempt before open context is available.
	if o.MergedHead != "" && (!validBuildOID(o.MergedHead) || o.Merge == (PRMergeReceipt{}) || o.State == PRMerged && o.MergedHead != o.Head) {
		return false
	}
	if o.DeferredHeadRevision != 0 && (o.DeferredHeadRevision < 2 || o.PullID == 0 || o.Merge != (PRMergeReceipt{}) ||
		o.State != PRClosed && o.State != PRUnavailable) {
		return false
	}
	switch o.State {
	case PRUnavailable:
		return o.Head == "" && o.Base == ""
	case PRPending, PRClosed, PRMerged:
		return o.PullID > 0 && validBuildOID(o.Head) && validBuildOID(o.Base) &&
			(o.State != PRMerged || o.Merge != (PRMergeReceipt{}))
	default:
		return false
	}
}

func (l *Local) GetPRObservation(owner project.ID, task TaskID) (PRObservation, error) {
	return readPRObservation(l.db, owner, task)
}

func readPRObservation(db recordGetter, owner project.ID, task TaskID) (PRObservation, error) {
	raw, err := db.Get(prObservationNamespace, buildIndexKey(owner, task))
	if err != nil || raw == nil {
		return PRObservation{}, err
	}
	var receipt PRObservation
	if jsonv2.Unmarshal(raw, &receipt, jsonv2.RejectUnknownMembers(true)) != nil || !receipt.valid() || receipt.ProjectID != owner || receipt.TaskID != task {
		return PRObservation{}, store.ErrCorrupt
	}
	return receipt, nil
}

// RecordPRObservation admits a trusted provider read only while its task and
// predecessor still match. Revision, immutable requirements and audit commit
// together; repeated polls cannot displace an already-pinned source.
func (l *Local) RecordPRObservation(ctx context.Context, expected Task, prior, next PRObservation, source *PRSource) error {
	return l.recordPRObservation(ctx, expected, prior, next, source, flow.Definition{})
}

func (r *Reservations) RecordPRObservation(ctx context.Context, expected Task, prior, next PRObservation, source *PRSource) error {
	_, definition := r.settings.Flow(expected.ProjectID)
	return r.local.recordPRObservation(ctx, expected, prior, next, source, definition)
}

func (l *Local) recordPRObservation(ctx context.Context, expected Task, prior, next PRObservation, source *PRSource, definition flow.Definition) error {
	at := l.now().UTC()
	next.ProjectID, next.TaskID, next.ObservedAt = expected.ProjectID, expected.ID, at
	if next.State == PRMerged {
		next.MergedHead = next.Head
		next.Merge.ObservedAt = at
	}
	if !next.valid() || next.DeferredHeadRevision != 0 || next.State != PRMerged && next.Merge != (PRMergeReceipt{}) || expected.PR.Identity != (BuildPull{Number: next.Pull.Number}).Revision(next.Pull.Repository).Identity ||
		source != nil && (next.State != PRPending || !source.Subject.valid() || !source.Context.Valid() ||
			source.Subject.Pull != next.Pull || source.Subject.ID != next.PullID ||
			source.Subject.Head.SHA != next.Head || source.Subject.Base.SHA != next.Base) {
		return ErrInvalid
	}
	return l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		task, _, err := readTask(view, expected.ProjectID, expected.ID)
		if err != nil {
			return nil, nil, err
		}
		stored, err := readPRObservation(view, task.ProjectID, task.ID)
		if err != nil {
			return nil, nil, err
		}
		if task.Revision != expected.Revision || stored != prior || stored.PullID != 0 &&
			(stored.Pull != next.Pull || next.PullID != 0 && stored.PullID != next.PullID) {
			return nil, nil, ErrConflict
		}
		replaced, err := legacyPhaseReplaced(view, definition, task.ProjectID, task.Phase)
		if err != nil || replaced {
			return nil, nil, err
		}
		return l.applyPRObservation(view, task, stored, next, source)
	})
}

func (l *Local) applyPRObservation(view store.RecordView, task Task, prior, next PRObservation, source *PRSource) ([]store.Change, []store.NewEvent, error) {
	if prior.DeferredHeadRevision > task.PRHeadRevision {
		return nil, nil, store.ErrCorrupt
	}
	if next.State != PRUnavailable && next.ProviderUpdatedAt.Before(prior.ProviderUpdatedAt) {
		return nil, nil, ErrConflict
	}
	if prior.Merge != (PRMergeReceipt{}) {
		if next.State != PRUnavailable && (next.State != PRMerged || next.Merge.Revision != prior.Merge.Revision ||
			prior.MergedHead != "" && next.MergedHead != prior.MergedHead ||
			!prior.Merge.MergedAt.IsZero() && !next.Merge.MergedAt.IsZero() && !next.Merge.MergedAt.Equal(prior.Merge.MergedAt)) {
			return nil, nil, ErrConflict
		}
		if next.MergedHead == "" {
			next.MergedHead = prior.MergedHead
		}
		observedMergeTime := next.Merge.MergedAt
		next.Merge = prior.Merge
		if next.Merge.MergedAt.IsZero() {
			next.Merge.MergedAt = observedMergeTime
		}
	}
	if next.State == PRClosed || next.State == PRUnavailable {
		next.DeferredHeadRevision = prior.DeferredHeadRevision
	}
	if next.State == PRUnavailable {
		next.PullID = prior.PullID
		next.ProviderUpdatedAt = prior.ProviderUpdatedAt
	}
	number := strconv.Itoa(next.Pull.Number)
	link, rawLink, err := read(view, intakeNamespace(task.ProjectID), number, decodeIntakeLink)
	if errors.Is(err, ErrNotFound) {
		link = prIntakeLink{Task: task.ID, Pull: next.Pull, PullID: next.PullID}
	} else if err != nil {
		return nil, nil, err
	} else if link.Task != task.ID || link.Pull != next.Pull || next.PullID != 0 && link.PullID != next.PullID {
		return nil, nil, ErrConflict
	}
	if next.PullID != 0 {
		if err := verifyObservedPull(view, task, next); err != nil {
			return nil, nil, err
		}
	}
	var changes []store.Change
	var events []store.NewEvent
	changedHead := next.State != PRUnavailable && next.Head != task.PR.Revision
	reopening := next.State == PRPending && prior.DeferredHeadRevision != 0 && prior.DeferredHeadRevision == task.PRHeadRevision
	if (changedHead || reopening) && !task.FlowCard && !task.halted() && (task.Phase == PhaseQA || task.Phase == PhaseShip) {
		if task.Revision == math.MaxUint64 || next.State == PRPending && task.ExternalReview && source == nil {
			return nil, nil, ErrConflict
		}
		event := workflowAudit(task, "workflow.pr_revision_changed")
		task = prRevisionResult(task, PRRevision{Identity: task.PR.Identity, Revision: next.Head})
		if next.State != PRPending {
			// Fence the prior attempt now, with no execution until a verified open read.
			task.Phase, task.Status = event.PreviousPhase, event.PreviousStatus
			if next.State == PRClosed {
				next.DeferredHeadRevision = task.PRHeadRevision
			}
		}
		task.Revision++
		task.UpdatedAt = l.updatedAt(task.UpdatedAt)
		event.Revision, event.At, event.Phase, event.Status, event.PR = task.Revision, task.UpdatedAt, task.Phase, task.Status, task.PR
		rawTask, _ := json.Marshal(task)
		audit, _ := json.Marshal(event)
		changes = append(changes, store.Change{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Value: rawTask})
		events = append(events, store.NewEvent{Namespace: auditNamespace, Data: audit})
	}
	if task.ExternalReview && source != nil && task.PR.Revision == next.Head && (len(rawLink) != 0 || task.PRHeadRevision != 0) {
		writes, err := l.observeExternalSource(view, task, *source, link, rawLink)
		if err != nil {
			return nil, nil, err
		}
		changes = append(changes, writes...)
	}
	previous := prior
	previous.ObservedAt = next.ObservedAt
	if previous == next && len(changes) == 0 {
		return nil, nil, nil
	}
	raw, _ := json.Marshal(next)
	changes = append(changes, store.Change{Namespace: prObservationNamespace, Key: buildIndexKey(task.ProjectID, task.ID), Value: raw})
	return changes, append(events, store.NewEvent{Namespace: prObservationNamespace, Data: raw}), nil
}

func verifyObservedPull(view store.RecordView, task Task, next PRObservation) error {
	if !task.ExternalReview {
		subject := QAPullSubject{Pull: next.Pull, ID: next.PullID}
		if err := verifyIntakeBuildOrigin(view, task, subject); err != nil {
			return err
		}
	}
	baseline, err := readLatestQABaseline(view, task.ProjectID, task.ID)
	if err == nil && baseline.RunID != "" && (baseline.Subject.Pull != next.Pull || baseline.Subject.ID != next.PullID) {
		return ErrConflict
	}
	return err
}

func attemptSourceKey(task Task) string {
	return buildIndexKey(task.ProjectID, task.ID) + "." + strconv.FormatUint(task.PRHeadRevision, 10)
}

func (l *Local) observeExternalSource(view store.RecordView, task Task, source PRSource, link prIntakeLink, rawLink []byte) ([]store.Change, error) {
	var receipt PRIntakeReceipt
	changes, _, err := l.intakeReviewChanges(view, task.ProjectID, task, source, &link, &receipt)
	if err != nil {
		return nil, err
	}
	data, _ := json.Marshal(link)
	if string(data) != string(rawLink) {
		changes = append(changes, store.Change{Namespace: intakeNamespace(task.ProjectID), Key: strconv.Itoa(link.Pull.Number), Value: data})
	}
	if task.PRHeadRevision != 0 {
		key := attemptSourceKey(task)
		// The validated task and its numeric revision form a valid store key.
		current, _ := view.Get(prAttemptSourceNamespace, key)
		if current != nil {
			if _, err := readLinkedIntakeSource(view, task.ProjectID, link, string(current)); err != nil {
				return nil, err
			}
		} else {
			changes = append(changes, store.Change{Namespace: prAttemptSourceNamespace, Key: key, Value: []byte(receipt.Current.ID)})
		}
	}
	return changes, nil
}

func (l *Local) CheckPRObservation(task Task, subject QAPullSubject) error {
	return checkPRObservation(l.db, task, subject)
}

func checkPRObservation(db recordGetter, task Task, subject QAPullSubject) error {
	current, err := readPRObservation(db, task.ProjectID, task.ID)
	if err != nil {
		return err
	}
	if current.State != "" && (current.State != PRPending ||
		current.Pull != subject.Pull || current.PullID != subject.ID || current.Head != subject.Head.SHA || current.Base != subject.Base.SHA) {
		return ErrConflict
	}
	return nil
}

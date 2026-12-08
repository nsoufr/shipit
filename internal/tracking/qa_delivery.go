package tracking

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

const qaDeliveryNamespace = "execution.qa_delivery"

var (
	ErrQADeliveryRevoked = errors.New("QA publication authority changed")
	ErrQADeliveryPaused  = errors.New("QA publication is paused")
)

type QADelivery struct {
	Dispatched bool
	Blocked    bool
	Result     publication.Result
	Reason     string
	RetryAt    time.Time `json:",omitzero"`
}

func (d QADelivery) valid(id string) bool {
	if !d.Dispatched {
		return d.Result == (publication.Result{}) && d.Reason != "" && d.Blocked == d.RetryAt.IsZero()
	}
	if d.Blocked || d.Result.ID != id {
		return false
	}
	switch d.Result.Status {
	case publication.Uncertain:
		return true
	case publication.Confirmed:
		return d.Result.Receipt.ObjectID > 0 && d.Reason == "" && d.RetryAt.IsZero()
	default:
		return false
	}
}

func (v QAVerdict) Publication(kind scm.PublicationKind) scm.Publication {
	baseline := v.Attempt.Baseline
	subject := baseline.Subject
	p := scm.Publication{ID: string(baseline.RunID) + "_" + string(kind), Project: baseline.ProjectID,
		Kind: kind, QA: true, Pull: subject.Pull, PullID: subject.ID, Head: subject.Head, Base: subject.Base, Body: v.Body}
	if kind == scm.PublishReview {
		p.Review = scm.Approve
		p.Body = "Shipit QA PASS for head `" + subject.Head.SHA + "` against base `" + subject.Base.SHA + "`."
	}
	return p
}

func (l *Local) GetQADelivery(id string) (QADelivery, error) {
	return readQADelivery(l.db, id)
}

func readQADelivery(db recordGetter, id string) (QADelivery, error) {
	raw, err := db.Get(qaDeliveryNamespace, id)
	if err != nil || raw == nil {
		return QADelivery{}, err
	}
	var delivery QADelivery
	if json.Unmarshal(raw, &delivery, json.RejectUnknownMembers(true)) != nil || !delivery.valid(id) {
		return QADelivery{}, store.ErrCorrupt
	}
	return delivery, nil
}

// CommitQADispatch shares the publication journal's one-shot CAS. The
// authorization fences are local; GitHub's preflight is a separate read.
func (l *Local) CommitQADispatch(verdict QAVerdict, intent scm.Publication, prior QADelivery,
	conditions []store.Condition, changes []store.Change, events []store.NewEvent) error {
	baseline := verdict.Attempt.Baseline
	authority, err := l.qaVerdictConditions(baseline.ProjectID, baseline.TaskID, func(db *eligibilityRecords, task Task) error {
		if !qaVerdictPosition(task, true, verdict.Outcome) || !baseline.matches(task) {
			return ErrQADeliveryRevoked
		}
		control, _, err := readProjectExecution(db, task.ProjectID)
		if err != nil {
			return err
		}
		if control.State != ExecutionEnabled {
			return ErrQADeliveryPaused
		}
		if err := checkVerdictAuthority(db, task, verdict); err != nil {
			return err
		}
		return readQAVerdictDeliveryAuthority(db, verdict, intent, prior)
	})
	if err != nil {
		return err
	}
	initial := QADelivery{Dispatched: true, Result: publication.Result{ID: intent.ID, Status: publication.Uncertain}}
	change, event := qaDeliveryWrite(intent.ID, initial)
	return l.db.WriteIf(append(conditions, authority...), append(changes, change), append(events, event))
}

func readQAVerdictDeliveryAuthority(db recordGetter, verdict QAVerdict, intent scm.Publication, prior QADelivery) error {
	if intent != verdict.Publication(intent.Kind) || intent.Kind != scm.PublishReport &&
		(intent.Kind != scm.PublishReview || verdict.Outcome != QAVerdictPass) {
		return ErrInvalid
	}
	key := string(verdict.Attempt.Baseline.RunID)
	committed, _, err := read(db, qaVerdictNamespace, key, decodeQAVerdict)
	if err != nil {
		return err
	}
	if !sameQAVerdict(committed, verdict) {
		return ErrConflict
	}
	current, err := readQADelivery(db, intent.ID)
	if err != nil {
		return err
	}
	if current != prior {
		return ErrConflict
	}
	return nil
}

func sameQAVerdict(a, b QAVerdict) bool {
	return a.Attempt == b.Attempt && a.Outcome == b.Outcome && a.Scope == b.Scope && a.TokenEnv == b.TokenEnv &&
		a.Body == b.Body && (a.Observed == nil && b.Observed == nil || a.Observed != nil && b.Observed != nil && *a.Observed == *b.Observed)
}

// RecordQADelivery keeps an actual dispatched result even if a newer human
// decision has since revoked authority for subsequent writes.
func (l *Local) RecordQADelivery(verdict QAVerdict, intent scm.Publication, prior, next QADelivery) error {
	if prior == next {
		return nil
	}
	if prior.Blocked || prior.Result.Status == publication.Confirmed || !next.valid(intent.ID) || next.Dispatched != prior.Dispatched {
		return ErrInvalid
	}
	var observed eligibilityRecords
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		return readQAVerdictDeliveryAuthority(&observed, verdict, intent, prior)
	})
	if err != nil {
		return err
	}
	change, event := qaDeliveryWrite(intent.ID, next)
	changes, events := []store.Change{change}, []store.NewEvent{event}
	if next.Result.Status == publication.Confirmed {
		at, err := l.executionMutationTime()
		if err != nil {
			return err
		}
		baseline := verdict.Attempt.Baseline
		entry := InboxEntry{ID: InboxID(newID()), ProjectID: baseline.ProjectID, Revision: 1, CreatedAt: at, UpdatedAt: at,
			InboxDraft: InboxDraft{Kind: InboxNotification, TaskID: baseline.TaskID,
				Message:    fmt.Sprintf("Shipit QA %s reconciled on the pinned review. GitHub object ID %d.", intent.Kind, next.Result.Receipt.ObjectID),
				Provenance: Provenance{Source: SourceUnknown, Author: "Shipit QA verdict", Reference: intent.ID}}}
		change, event, err := inboxWrite(entry, "inbox.created")
		if err != nil {
			return err
		}
		observed.conditions = append(observed.conditions, store.Condition{Namespace: change.Namespace, Key: change.Key})
		changes, events = append(changes, change), append(events, event)
	}
	return l.db.WriteIf(observed.conditions, changes, events)
}

func qaDeliveryWrite(id string, delivery QADelivery) (store.Change, store.NewEvent) {
	raw, _ := json.Marshal(delivery)
	return store.Change{Namespace: qaDeliveryNamespace, Key: id, Value: raw}, store.NewEvent{Namespace: qaDeliveryNamespace, Data: raw}
}

func (l *Local) NoticeQADelivery(verdict QAVerdict, intent scm.Publication, delivery QADelivery) error {
	if delivery.Reason == "" {
		return nil
	}
	baseline := verdict.Attempt.Baseline
	action := "Inspect the publication evidence and verify the upstream repository, current PR and actor permissions."
	if delivery.Reason == QASourceChangedReason {
		action = "The earlier local PASS remains recorded. Inspect the current PR and source receipts. RetryQA does not reopen tasks already in Ship."
	}
	if !delivery.Blocked && !delivery.Dispatched {
		action = "Restore the configured upstream or actor access. Shipit can safely resume this operation before dispatch."
	}
	if delivery.Dispatched {
		action = "Inspect the upstream PR. Shipit only reconciles this dispatched operation through read-only checks."
	}
	return l.NoticeQABaselinePrerequisite(baseline.ProjectID, baseline.TaskID, intent.ID,
		"Shipit QA "+string(intent.Kind)+" delivery: "+delivery.Reason, action)
}

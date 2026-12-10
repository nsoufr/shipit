package tracking

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const (
	MergeLocalBlock = "local_block"
	MergeUncertain  = "uncertain"
	MergeRejected   = "rejected"
	MergeConfirmed  = "confirmed"
	MergeObserved   = "observed"
	mergeAudit      = "pr.merge"
)

// MergeReceipt keeps the user intent, the result of the PUT and any independent
// provider observation. An observed merge never assigns causality to Shipit.
type MergeReceipt struct {
	ProjectID       project.ID           `json:"project_id"`
	TaskID          TaskID               `json:"task_id,omitempty"`
	Pull            scm.PullRequest      `json:"pull"`
	PullID          int64                `json:"pull_id"`
	Head            string               `json:"expected_head"`
	Scope           scm.PublicationScope `json:"scope"`
	Force           bool                 `json:"force"`
	Version         uint64               `json:"version"`
	TaskRevision    uint64               `json:"task_revision,omitempty"`
	DecisionVersion uint64               `json:"decision_version,omitempty"`
	HeadGeneration  uint64               `json:"head_generation,omitempty"`
	Gates           []scm.MergeGate      `json:"gates"`
	Status          string               `json:"status"`
	HTTPStatus      int                  `json:"http_status,omitempty"`
	Failure         scm.ErrorKind        `json:"provider_failure,omitempty"`
	ResultRevision  string               `json:"result_revision,omitempty"`
	IntentAt        time.Time            `json:"intent_at"`
	ResultAt        time.Time            `json:"result_at,omitzero"`
	Observation     PRMergeReceipt       `json:"merge,omitzero"`
	MergerID        int64                `json:"merger_id,omitempty"`
}

func (m MergeReceipt) Valid() bool {
	if !m.ProjectID.Valid() || !m.Pull.Repository.ValidPublicationRepository() || m.Pull.Number <= 0 ||
		m.PullID <= 0 || !validBuildOID(m.Head) || m.Scope.Provider != "github" || m.Scope.AuthorID <= 0 ||
		m.Scope.Endpoint == "" || m.Version == 0 || m.IntentAt.IsZero() || m.TaskID != "" && !m.TaskID.Valid() ||
		m.Observation != (PRMergeReceipt{}) && (!validBuildOID(m.Observation.Revision) || m.Observation.ObservedAt.IsZero()) ||
		m.MergerID < 0 || m.MergerID != 0 && m.Observation == (PRMergeReceipt{}) {
		return false
	}
	switch m.Status {
	case MergeLocalBlock, MergeUncertain, MergeRejected:
		return m.ResultRevision == ""
	case MergeConfirmed:
		return validBuildOID(m.ResultRevision) && !m.ResultAt.IsZero()
	case MergeObserved:
		return m.Observation != (PRMergeReceipt{})
	default:
		return false
	}
}

func (m MergeReceipt) ConflictingEvidence() bool {
	return m.ResultRevision != "" && m.Observation.Revision != "" && m.ResultRevision != m.Observation.Revision
}

func (m MergeReceipt) Merged() bool {
	return m.Status == MergeConfirmed || m.Observation != (PRMergeReceipt{})
}

type MergeAuthority struct {
	Task        Task
	Observation PRObservation
	Prior       MergeReceipt
}

func mergeNamespace(owner project.ID) string { return mergeAudit + "." + string(owner) }

func mergeKey(pull scm.PullRequest) string { return strconv.Itoa(pull.Number) }

func readMerge(db recordGetter, owner project.ID, pull scm.PullRequest) (MergeReceipt, error) {
	receipt, _, err := read(db, mergeNamespace(owner), mergeKey(pull), decodeMerge)
	if errors.Is(err, ErrNotFound) {
		return MergeReceipt{}, nil
	}
	if err == nil && (receipt.ProjectID != owner || receipt.Pull != pull) {
		err = ErrConflict
	}
	return receipt, err
}

func decodeMerge(namespace, key string, raw []byte) (MergeReceipt, error) {
	var m MergeReceipt
	if jsonv2.Unmarshal(raw, &m, jsonv2.RejectUnknownMembers(true)) != nil || !m.Valid() ||
		namespace != mergeNamespace(m.ProjectID) || key != mergeKey(m.Pull) {
		return MergeReceipt{}, store.ErrCorrupt
	}
	return m, nil
}

func (l *Local) ListMerges(owner project.ID, page PageRequest) (Page[MergeReceipt], error) {
	return list(l.db, mergeNamespace(owner), page, func(key string) bool {
		n, err := strconv.Atoi(key)
		return err == nil && n > 0 && strconv.Itoa(n) == key
	}, decodeMerge)
}

func (l *Local) LoadMergeAuthority(owner project.ID, pull scm.PullRequest, explicit TaskID) (MergeAuthority, error) {
	var authority MergeAuthority
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		authority.Task, err = findIntakeTask(view, owner, (BuildPull{Number: pull.Number}).Revision(pull.Repository).Identity)
		if err != nil {
			return err
		}
		if explicit != "" && authority.Task.ID != explicit {
			return ErrConflict
		}
		authority.Prior, err = readMerge(view, owner, pull)
		if err != nil || authority.Task.ID == "" {
			return err
		}
		authority.Observation, err = readPRObservation(view, owner, authority.Task.ID)
		return err
	})
	return authority, err
}

// BeginMerge consumes one explicit invocation. The journal's uncertain state
// is the one-shot dispatch grant, written before exposing any remote write.
func (l *Local) BeginMerge(ctx context.Context, intent MergeReceipt, subject QAPullSubject, source *scm.PullContext,
	expected MergeAuthority, observed PRMergeReceipt, mergerID int64, closed bool) (MergeReceipt, bool, error) {
	var saved MergeReceipt
	var granted bool
	err := l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		prior, err := readMerge(view, intent.ProjectID, intent.Pull)
		if err != nil {
			return nil, nil, err
		}
		if prior.Version != 0 && (prior.Scope != intent.Scope || prior.PullID != intent.PullID) {
			return nil, nil, ErrConflict
		}
		if prior.Merged() || prior.Status == MergeUncertain || prior.Version != expected.Prior.Version {
			saved = prior
			return l.mergeObservation(prior, &saved, observed, mergerID)
		}
		if prior.Version == math.MaxUint64 {
			return nil, nil, ErrConflict
		}
		task, err := findIntakeTask(view, intent.ProjectID, (BuildPull{Number: intent.Pull.Number}).Revision(intent.Pull.Repository).Identity)
		if err != nil {
			return nil, nil, err
		}
		if task.ID != expected.Task.ID || task.Revision != expected.Task.Revision {
			return nil, nil, ErrConflict
		}
		intent.TaskID, intent.Version, intent.IntentAt = task.ID, prior.Version+1, l.now().UTC()
		intent.TaskRevision, intent.DecisionVersion, intent.HeadGeneration = task.Revision, task.DecisionVersion, task.PRHeadRevision
		if task.ID != "" {
			current, err := readPRObservation(view, task.ProjectID, task.ID)
			if err != nil {
				return nil, nil, err
			}
			if current != expected.Observation || current.PullID != 0 && (current.Pull != intent.Pull || current.PullID != intent.PullID) {
				return nil, nil, ErrConflict
			}
			if err := verifyObservedPull(view, task, PRObservation{Pull: intent.Pull, PullID: intent.PullID}); err != nil {
				return nil, nil, err
			}
			if err := verifyMergeIntake(view, task, intent); err != nil {
				return nil, nil, err
			}
			if observed == (PRMergeReceipt{}) && (task.halted() || current.Merge != (PRMergeReceipt{})) {
				return nil, nil, ErrConflict
			}
			if observed == (PRMergeReceipt{}) {
				if err := checkQAOwnership(view, task); err != nil {
					return nil, nil, err
				}
			}
		}
		saved = intent
		if observed != (PRMergeReceipt{}) {
			saved.Status = MergeObserved
			return l.mergeObservation(saved, &saved, observed, mergerID)
		}
		qa, err := mergeQAGate(view, task, subject, source)
		if err != nil {
			return nil, nil, err
		}
		saved.Gates = append(append([]scm.MergeGate(nil), saved.Gates...), scm.MergeGate{Name: "current_qa", State: qa})
		saved.Status = MergeUncertain
		for i := range saved.Gates {
			if saved.Gates[i].State != scm.MergePassed {
				saved.Gates[i].Bypassed = saved.Force && !closed
				if !saved.Gates[i].Bypassed {
					saved.Status = MergeLocalBlock
				}
			}
		}
		if closed {
			saved.Status = MergeLocalBlock
			saved.Gates = append(saved.Gates, scm.MergeGate{Name: "open_pull", State: scm.MergeBlocked})
		}
		granted = saved.Status == MergeUncertain
		return mergeWrite(saved)
	})
	return saved, err == nil && granted, err
}

func verifyMergeIntake(view store.RecordView, task Task, intent MergeReceipt) error {
	link, _, err := read(view, intakeNamespace(task.ProjectID), mergeKey(intent.Pull), decodeIntakeLink)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err == nil && (link.Task != task.ID || link.Pull != intent.Pull || link.PullID != intent.PullID) {
		return ErrConflict
	}
	return err
}

func mergeQAGate(view store.RecordView, task Task, subject QAPullSubject, source *scm.PullContext) (string, error) {
	if !qaVerdictPosition(task, true, QAVerdictPass) {
		return scm.MergeMissing, nil
	}
	latest, err := readLatestQABaseline(view, task.ProjectID, task.ID)
	if err != nil {
		return "", err
	}
	if latest.RunID == "" || !latest.matches(task) || latest.Subject != subject {
		return scm.MergeMissing, nil
	}
	verdict, _, err := read(view, qaVerdictNamespace, string(latest.RunID), decodeQAVerdict)
	if errors.Is(err, ErrNotFound) || err == nil && verdict.Outcome != QAVerdictPass {
		return scm.MergeMissing, nil
	}
	if err != nil {
		return "", err
	}
	if source != nil {
		pinned, gaps, err := externalReviewSource(view, task, subject)
		if err != nil {
			return "", err
		}
		if pinned == nil || len(gaps) != 0 || (PRSource{Subject: subject, Context: *source}).key() != pinned.ID {
			return scm.MergeMissing, nil
		}
	}
	records := eligibilityRecords{view: view}
	if err := checkVerdictAuthority(&records, task, verdict); errors.Is(err, ErrConflict) {
		return scm.MergeMissing, nil
	} else if err != nil {
		return "", err
	}
	return scm.MergePassed, nil
}

// FinishMerge records the actual reply even if task authority changed after
// dispatch, or an independent observation arrived before the reply.
func (l *Local) FinishMerge(intent MergeReceipt, revision string, kind scm.ErrorKind, httpStatus int, rejected bool) (MergeReceipt, error) {
	var saved MergeReceipt
	err := l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		var err error
		saved, err = readMerge(view, intent.ProjectID, intent.Pull)
		if err != nil {
			return nil, nil, err
		}
		if saved.Version != intent.Version || saved.Status != MergeUncertain || !saved.ResultAt.IsZero() {
			return nil, nil, ErrConflict
		}
		saved.ResultAt, saved.ResultRevision, saved.Failure, saved.HTTPStatus = l.now().UTC(), revision, kind, httpStatus
		if revision != "" {
			saved.Status = MergeConfirmed
		} else if rejected {
			saved.Status = MergeRejected
		}
		return mergeWrite(saved)
	})
	return saved, err
}

func (l *Local) ReconcileMerge(prior MergeReceipt, observed PRMergeReceipt, mergerID int64) error {
	return l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		next, err := readMerge(view, prior.ProjectID, prior.Pull)
		if err != nil || next.Version != prior.Version {
			return nil, nil, err
		}
		return l.mergeObservation(next, &next, observed, mergerID)
	})
}

func (l *Local) mergeObservation(prior MergeReceipt, next *MergeReceipt, observed PRMergeReceipt, mergerID int64) ([]store.Change, []store.NewEvent, error) {
	if observed == (PRMergeReceipt{}) {
		return nil, nil, nil
	}
	if prior.Observation.Revision != "" && (prior.Observation.Revision != observed.Revision || !prior.Observation.MergedAt.IsZero() && !observed.MergedAt.IsZero() &&
		!prior.Observation.MergedAt.Equal(observed.MergedAt) || prior.MergerID != 0 && mergerID != 0 && prior.MergerID != mergerID) {
		return nil, nil, ErrConflict
	}
	if prior.Observation.Revision != "" {
		observed.ObservedAt = prior.Observation.ObservedAt
		if observed.MergedAt.IsZero() {
			observed.MergedAt = prior.Observation.MergedAt
		}
	}
	if observed.ObservedAt.IsZero() {
		observed.ObservedAt = l.now().UTC()
	}
	mergerID = max(mergerID, prior.MergerID)
	if prior.Observation == observed && prior.MergerID == mergerID {
		return nil, nil, nil
	}
	next.Observation, next.MergerID = observed, mergerID
	return mergeWrite(*next)
}

func mergeWrite(m MergeReceipt) ([]store.Change, []store.NewEvent, error) {
	if !m.Valid() {
		return nil, nil, ErrInvalid
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	return []store.Change{{Namespace: mergeNamespace(m.ProjectID), Key: mergeKey(m.Pull), Value: raw}},
		[]store.NewEvent{{Namespace: mergeAudit, Data: raw}}, nil
}

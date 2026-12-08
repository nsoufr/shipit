package tracking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const (
	PRIntakeCreated  = "created"
	PRIntakeLinked   = "linked"
	PRIntakeMismatch = "subject_mismatch"
)

// PRSource is one bounded observation of the upstream pull and its evidence.
type PRSource struct {
	Subject QAPullSubject   `json:"subject"`
	Context scm.PullContext `json:"context"`
}

// PRSourceSnapshot preserves the first time this exact source was recorded.
type PRSourceSnapshot struct {
	PRSource
	ID         string    `json:"id"`
	RecordedAt time.Time `json:"recorded_at"`
}

type PRIntakeReceipt struct {
	Task           Task              `json:"task"`
	Disposition    string            `json:"disposition"`
	Snapshot       *PRSourceSnapshot `json:"snapshot,omitempty"`
	Current        PRSourceSnapshot  `json:"current"`
	ContextChanged bool              `json:"context_changed"`
}

func (r PRIntakeReceipt) Valid() bool {
	if !r.Task.Valid() || !r.Current.valid() || !strings.EqualFold(r.Task.PR.Identity, r.Current.Subject.revision().Identity) {
		return false
	}
	if r.ContextChanged && r.Snapshot == nil || r.Snapshot != nil && (!r.Snapshot.valid() || !sameIntakePull(r.Snapshot.Subject, r.Current.Subject)) {
		return false
	}
	switch r.Disposition {
	case PRIntakeCreated:
		return r.Task.ExternalReview && r.Task.PR == r.Current.Subject.revision() && r.Snapshot != nil && r.Snapshot.ID == r.Current.ID
	case PRIntakeLinked:
		return r.Snapshot != nil && !intakeSubjectMismatch(r.Task.PR.Revision, r.Snapshot, r.Current.Subject)
	case PRIntakeMismatch:
		return intakeSubjectMismatch(r.Task.PR.Revision, r.Snapshot, r.Current.Subject)
	default:
		return false
	}
}

func intakeSubjectMismatch(trackedHead string, snapshot *PRSourceSnapshot, observed QAPullSubject) bool {
	return trackedHead != observed.Head.SHA || snapshot != nil && snapshot.Subject != observed
}

func (s PRSourceSnapshot) valid() bool {
	return !s.RecordedAt.IsZero() && s.Subject.valid() && s.Context.Valid() && s.ID == s.PRSource.key()
}

func (s PRSource) key() string {
	// Provider reads produce valid UTF-8 and only JSON value fields.
	data, _ := json.Marshal(s)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type prIntakeLink struct {
	Task        TaskID          `json:"task"`
	Pull        scm.PullRequest `json:"pull"`
	PullID      int64           `json:"pull_id"`
	Snapshot    string          `json:"snapshot,omitempty"`
	Latest      string          `json:"latest,omitempty"`
	UseOriginal bool            `json:"use_original,omitempty"`
}

func sameIntakePull(first, second QAPullSubject) bool {
	return first.Pull == second.Pull && first.ID == second.ID
}

func intakeNamespace(owner project.ID) string {
	return "pr.intake." + string(owner)
}

func intakeSourceNamespace(owner project.ID) string {
	return "pr.source." + string(owner)
}

// IntakeExternalReview links a provider-verified source without altering an
// existing task. Select the task, persist evidence and append audit history in
// one writer snapshot, including when another workflow has just linked a pull.
func (l *Local) IntakeExternalReview(ctx context.Context, owner project.ID, source PRSource) (PRIntakeReceipt, error) {
	if !owner.Valid() || !source.Subject.valid() || !source.Context.Valid() {
		return PRIntakeReceipt{}, ErrInvalid
	}
	namespace := intakeNamespace(owner)
	number := strconv.Itoa(source.Subject.Pull.Number)
	revision := source.Subject.revision()
	var receipt PRIntakeReceipt
	err := l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if _, _, err := readProject(view, owner); err != nil {
			return nil, nil, err
		}
		task, err := findIntakeTask(view, owner, revision.Identity)
		if err != nil {
			return nil, nil, err
		}
		if task.ID != "" && !task.ExternalReview {
			if err := verifyIntakeBuildOrigin(view, task, source.Subject); err != nil {
				return nil, nil, err
			}
		}
		link, rawLink, err := read(view, namespace, number, decodeIntakeLink)
		if errors.Is(err, ErrNotFound) {
			link = prIntakeLink{Pull: source.Subject.Pull, PullID: source.Subject.ID}
		} else if err != nil {
			return nil, nil, err
		} else if link.Task != task.ID || link.Pull != source.Subject.Pull || link.PullID != source.Subject.ID {
			return nil, nil, ErrConflict
		}
		changes, event, err := l.intakeReviewChanges(view, owner, task, source, &link, &receipt)
		if err != nil {
			return nil, nil, err
		}
		data, _ := json.Marshal(link)
		if string(data) != string(rawLink) {
			changes = append(changes, store.Change{Namespace: namespace, Key: number, Value: data})
		}
		if len(changes) == 0 {
			return nil, nil, nil
		}
		audit, err := json.Marshal(event)
		if err != nil {
			return nil, nil, ErrInvalid
		}
		return changes, []store.NewEvent{{Namespace: auditNamespace, Data: audit}}, nil
	})
	if err != nil {
		return PRIntakeReceipt{}, err
	}
	return receipt, nil
}

func (l *Local) intakeReviewChanges(view store.RecordView, owner project.ID, task Task, source PRSource,
	link *prIntakeLink, receipt *PRIntakeReceipt) ([]store.Change, AuditEvent, error) {
	at := l.now().UTC()
	if at.IsZero() {
		return nil, AuditEvent{}, ErrInvalid
	}
	var changes []store.Change
	revision := source.Subject.revision()
	disposition := PRIntakeLinked
	if task.ID == "" {
		title := source.Context.Title
		if strings.TrimSpace(title) == "" {
			title = "Review " + revision.Identity
		}
		task, _ = newTaskRecord(owner, NewTask{Title: title, OriginalReport: source.Context.Body},
			Task{Phase: PhaseQA, Status: StatusQueued, ExternalReview: true, PR: revision}, "workflow.external_review_created", at)
		data, err := json.Marshal(task)
		if err != nil {
			return nil, AuditEvent{}, ErrInvalid
		}
		changes = append(changes, store.Change{Namespace: taskNamespace(owner), Key: string(task.ID), Value: data})
		disposition = PRIntakeCreated
		link.UseOriginal = true
	}
	link.Task = task.ID
	// Validate the immutable sources already referenced by the link before
	// a new observation can replace Latest or create a new source record.
	var snapshot *PRSourceSnapshot
	if link.Snapshot != "" {
		pinned, err := readLinkedIntakeSource(view, owner, *link, link.Snapshot)
		if err != nil {
			return nil, AuditEvent{}, err
		}
		snapshot = &pinned
		if link.Latest != link.Snapshot {
			if _, err := readLinkedIntakeSource(view, owner, *link, link.Latest); err != nil {
				return nil, AuditEvent{}, err
			}
		}
	}

	sourceID := source.key()
	current, _, err := read(view, intakeSourceNamespace(owner), sourceID, decodeIntakeSource)
	if errors.Is(err, ErrNotFound) {
		current = PRSourceSnapshot{PRSource: source, ID: sourceID, RecordedAt: at}
		data, err := json.Marshal(current)
		if err != nil {
			return nil, AuditEvent{}, ErrInvalid
		}
		changes = append(changes, store.Change{Namespace: intakeSourceNamespace(owner), Key: current.ID, Value: data})
	} else if err != nil {
		return nil, AuditEvent{}, err
	}

	if task.PR.Revision == source.Subject.Head.SHA {
		link.Latest = current.ID
		if snapshot == nil {
			link.Snapshot = current.ID
			snapshot = &current
		}
	}
	if intakeSubjectMismatch(task.PR.Revision, snapshot, source.Subject) {
		disposition = PRIntakeMismatch
	}
	*receipt = PRIntakeReceipt{Task: task, Disposition: disposition, Snapshot: snapshot, Current: current, ContextChanged: snapshot != nil && snapshot.Subject.Head == source.Subject.Head && !reflect.DeepEqual(snapshot.Context, source.Context)}
	event := AuditEvent{Kind: "workflow.pr_intake_" + disposition, ProjectID: owner, TaskID: task.ID,
		Revision: task.Revision, Phase: task.Phase, Status: task.Status, PR: task.PR, At: at}
	return changes, event, nil
}

func verifyIntakeBuildOrigin(view store.RecordView, task Task, subject QAPullSubject) error {
	build, err := readLatestBuild(view, task)
	if err != nil {
		return err
	}
	pull := build.CurrentPull
	if pull == (BuildPull{}) {
		pull = build.Prior
	}
	if pull != (BuildPull{}) && (pull.ID != subject.ID || pull.Number != subject.Pull.Number ||
		build.SCM.Repository != subject.Pull.Repository) {
		return ErrConflict
	}
	return nil
}

func findIntakeTask(view store.RecordView, owner project.ID, identity string) (Task, error) {
	namespace := taskNamespace(owner)
	var match Task
	for after := ""; ; {
		rows, err := view.Scan(namespace, after, MaxPageSize)
		if err != nil {
			return Task{}, err
		}
		for _, row := range rows {
			task, err := decodeTask(namespace, row.Key, row.Value)
			if err != nil {
				return Task{}, err
			}
			if strings.EqualFold(task.PR.Identity, identity) {
				if match.ID != "" {
					return Task{}, ErrConflict
				}
				match = task
			}
		}
		if len(rows) < MaxPageSize {
			return match, nil
		}
		after = rows[len(rows)-1].Key
	}
}

func decodeIntakeLink(_ string, key string, data []byte) (prIntakeLink, error) {
	var link prIntakeLink
	if jsonv2.Unmarshal(data, &link, jsonv2.RejectUnknownMembers(true)) != nil || !link.Task.Valid() || !link.Pull.Repository.ValidPublicationRepository() ||
		link.Pull.Number <= 0 || strconv.Itoa(link.Pull.Number) != key || link.PullID <= 0 ||
		(link.Snapshot != "") != (link.Latest != "") || link.Snapshot != "" && (!project.ID(link.Snapshot).Valid() || !project.ID(link.Latest).Valid()) ||
		link.UseOriginal && link.Snapshot == "" {
		return prIntakeLink{}, store.ErrCorrupt
	}
	return link, nil
}

func decodeIntakeSource(_ string, key string, data []byte) (PRSourceSnapshot, error) {
	var source PRSourceSnapshot
	if jsonv2.Unmarshal(data, &source, jsonv2.RejectUnknownMembers(true)) != nil || !source.valid() || source.ID != key {
		return PRSourceSnapshot{}, store.ErrCorrupt
	}
	return source, nil
}

// ExternalReviewSource returns the pinned requirements for this QA decision.
// A legacy task linked after creation keeps its manual requirements until a
// human selects one of its verified sources via RetryQA.
func (l *Local) ExternalReviewSource(task Task, subject QAPullSubject) (*PRSourceSnapshot, []string, error) {
	var snapshot *PRSourceSnapshot
	var gaps []string
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		snapshot, gaps, err = externalReviewSource(view, task, subject)
		return err
	})
	return snapshot, gaps, err
}

func externalReviewSource(db recordGetter, task Task, subject QAPullSubject) (*PRSourceSnapshot, []string, error) {
	if !task.ExternalReview {
		return nil, nil, nil
	}
	var snapshot *PRSourceSnapshot
	var gaps []string
	link, _, err := read(db, intakeNamespace(task.ProjectID), strconv.Itoa(subject.Pull.Number), decodeIntakeLink)
	if errors.Is(err, ErrNotFound) || err == nil && link.Task != task.ID {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if link.Pull != subject.Pull || link.PullID != subject.ID {
		return nil, nil, ErrConflict
	}
	selected := ""
	if link.UseOriginal {
		selected = link.Snapshot
	}
	if task.PRHeadRevision != 0 {
		selected = ""
		pinned, err := db.Get(prAttemptSourceNamespace, attemptSourceKey(task))
		if err != nil {
			return nil, nil, err
		}
		if pinned != nil {
			selected = string(pinned)
		}
	}
	if task.DecisionVersion != 0 {
		decision, err := readDecision(db, task, task.DecisionVersion)
		if err != nil {
			return nil, nil, err
		}
		if decision.PRSource != "" && decision.PR == task.PR && decision.ReviewedRevision >= task.PRHeadRevision {
			selected = decision.PRSource
		}
	}
	if selected == "" {
		gaps = append(gaps, "No verified intake source was pinned for this external QA attempt.")
	} else {
		source, err := readLinkedIntakeSource(db, task.ProjectID, link, selected)
		if err != nil {
			return nil, nil, err
		}
		snapshot = &source
		gaps = append(gaps, source.Context.Gaps...)
		for _, issue := range source.Context.Issues {
			if issue.Gap != "" {
				gaps = append(gaps, "GitHub issue #"+strconv.Itoa(issue.Number)+": "+issue.Gap)
			}
		}
		if source.Subject != subject {
			gaps = append(gaps, "Pinned external requirements were captured for a different PR subject.")
		}
	}
	if link.Latest != "" && selected != link.Latest {
		latest, err := readLinkedIntakeSource(db, task.ProjectID, link, link.Latest)
		if err != nil {
			return nil, nil, err
		}
		if latest.Subject == subject {
			gaps = append(gaps, "The latest recorded PR context differs from this attempt's pinned source. To review it after this attempt ends, use `shipit task decision retry-qa --pr-source "+latest.ID+"` with the current task revision and PR.")
		}
	}
	return snapshot, gaps, nil
}

func readLinkedIntakeSource(view recordGetter, owner project.ID, link prIntakeLink, id string) (PRSourceSnapshot, error) {
	source, _, err := read(view, intakeSourceNamespace(owner), id, decodeIntakeSource)
	if err != nil || source.Subject.Pull != link.Pull || source.Subject.ID != link.PullID {
		return PRSourceSnapshot{}, store.ErrCorrupt
	}
	return source, nil
}

func (l *Local) selectPRIntakeSource(task Task, id string, recovery *QABaseRecovery) (store.Condition, error) {
	if !task.ExternalReview {
		return store.Condition{}, ErrInvalid
	}
	_, number, _ := strings.Cut(task.PR.Identity, "#")
	namespace := intakeNamespace(task.ProjectID)
	link, raw, err := read(l.db, namespace, number, decodeIntakeLink)
	if err != nil {
		return store.Condition{}, err
	}
	if link.Task != task.ID || link.Latest != id {
		return store.Condition{}, ErrConflict
	}
	source, err := readLinkedIntakeSource(l.db, task.ProjectID, link, id)
	if err != nil {
		return store.Condition{}, err
	}
	if !strings.EqualFold(source.Subject.revision().Identity, task.PR.Identity) ||
		source.Subject.Head.SHA != task.PR.Revision || recovery != nil && source.Subject != recovery.Current {
		return store.Condition{}, ErrConflict
	}
	return store.Condition{Namespace: namespace, Key: number, Expected: raw}, nil
}

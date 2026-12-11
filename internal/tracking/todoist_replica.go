package tracking

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"slices"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	TodoistReadyNamespace         = "todoist.ready"
	TodoistPlacementHoldNamespace = "todoist.placement-hold"
)

// EffectiveTrackingBackend resolves the daemon-owned transport override.
// The same materialized workflow is used for both verified transports.
func (l *Local) EffectiveTrackingBackend(owner project.ID, configured config.Backend) config.Backend {
	raw, err := l.db.Get(TodoistReadyNamespace, string(owner))
	if err != nil {
		return ""
	}
	if validID(string(raw)) {
		return config.Todoist
	}
	if configured == config.Local {
		return config.Local
	}
	return ""
}

// TodoistTaskSource reads current task and graph conditions for the remote
// dispatch fence. The store applies these checks before a request can start.
func (l *Local) TodoistTaskSource(owner project.ID, task TaskID) (Task, TaskRelationships, []store.Condition, error) {
	var record Task
	var relationships TaskRelationships
	var checks []store.Condition
	err := l.db.ReadRecords(func(view store.RecordView) error {
		t, raw, err := readTask(view, owner, task)
		if err != nil {
			return err
		}
		graph, graphRaw, err := readTaskGraph(view, owner)
		if err != nil {
			return err
		}
		record, relationships = t, graph.relationships(task)
		checks = []store.Condition{
			{Namespace: taskNamespace(owner), Key: string(task), Expected: raw},
			{Namespace: relationshipNamespace, Key: string(owner), Expected: graphRaw},
		}
		return nil
	})
	return record, relationships, checks, err
}

type TodoistReplicaChange struct {
	Conditions []store.Condition
	Changes    []store.Change
	Events     []store.NewEvent
	Err        error
}

// Put stages reconciliation metadata. A serialization failure prevents the
// entire replica commit, including any paired workflow or cursor changes.
func (w *TodoistReplicaChange) Put(namespace, key string, value any) store.Change {
	raw, err := jsonv2.Marshal(value)
	w.Err = errors.Join(w.Err, err)
	change := store.Change{Namespace: namespace, Key: key, Value: raw}
	w.Changes = append(w.Changes, change)
	return change
}

func (w *TodoistReplicaChange) add(namespace, key string, before []byte, record any, event AuditEvent) {
	raw, recordErr := json.Marshal(record)
	data, eventErr := json.Marshal(event)
	w.Err = errors.Join(w.Err, recordErr, eventErr)
	w.Conditions = append(w.Conditions, store.Condition{Namespace: namespace, Key: key, Expected: before})
	w.Changes = append(w.Changes, store.Change{Namespace: namespace, Key: key, Value: raw})
	w.Changes = dependencyPlacementWrites(w.Changes, event)
	w.Events = append(w.Events, store.NewEvent{Namespace: auditNamespace, Data: data})
}

// PrepareTodoistTask plans a materialized content mutation. Every proposed
// row is fenced by the exact previous bytes and can be committed with the
// matching provider binding and read checkpoint.
func (l *Local) PrepareTodoistTask(owner project.ID, id TaskID, rev uint64, draft TaskDraft, parent TaskID, initial Task) (Task, TodoistReplicaChange, error) {
	var task Task
	var write TodoistReplicaChange
	if !validTaskDraft(draft) {
		return task, write, ErrInvalid
	}
	if id != "" {
		record, before, err := l.readTask(owner, id)
		if err != nil {
			return task, write, err
		}
		if record.Revision != rev || rev == math.MaxUint64 || parent != "" {
			return task, write, ErrConflict
		}
		record, event := l.editTaskContent(record, draft, "task.todoist_content")
		write.add(taskNamespace(owner), string(id), before, record, event)
		return record, write, write.Err
	}
	if _, err := l.GetProject(owner); err != nil {
		return task, write, err
	}
	draftTask := NewTask{Title: draft.Title, OriginalReport: draft.Description, Priority: draft.Priority, Labels: draft.Labels}
	record, event := newTaskRecord(owner, draftTask, initial, "task.todoist_intake", l.now().UTC())
	write.add(taskNamespace(owner), string(record.ID), nil, record, event)
	if parent != "" {
		if _, err := l.GetTask(owner, parent); err != nil {
			return task, write, err
		}
		graph, before, err := l.readTaskGraph(owner)
		if err != nil {
			return task, write, err
		}
		graph.Parents[record.ID] = parent
		if err := graph.advanceReview(record.ID, parent); err != nil {
			return task, write, err
		}
		link := AuditEvent{Kind: "task.parent_changed", ProjectID: owner, TaskID: record.ID, ParentID: parent, At: event.At}
		write.add(relationshipNamespace, string(owner), before, graph, link)
	}
	return record, write, write.Err
}

func (l *Local) editTaskContent(record Task, draft TaskDraft, kind string) (Task, AuditEvent) {
	record.Title = draft.Title
	record.Description = draft.Description
	record.Priority = withDefaultPriority(draft.Priority)
	record.Labels = slices.Clone(draft.Labels)
	record.Revision++
	record.UpdatedAt = l.updatedAt(record.UpdatedAt)
	return record, AuditEvent{Kind: kind, ProjectID: record.ProjectID, TaskID: record.ID, Revision: record.Revision, At: record.UpdatedAt}
}

// PrepareTodoistComment appends an observed version rather than rewriting the
// original immutable local comment. The caller commits provider identity too.
func (l *Local) PrepareTodoistComment(owner project.ID, task TaskID, draft CommentDraft) (Comment, TodoistReplicaChange, error) {
	var write TodoistReplicaChange
	if !validText(draft.Body, "") || !draft.Provenance.Valid() {
		return Comment{}, write, ErrInvalid
	}
	if _, err := l.GetTask(owner, task); err != nil {
		return Comment{}, write, err
	}
	record := Comment{ID: CommentID(newID()), ProjectID: owner, TaskID: task, Body: draft.Body, Provenance: draft.Provenance, RecordedAt: l.now().UTC()}
	event := AuditEvent{Kind: "comment.todoist_observed", ProjectID: owner, TaskID: task, CommentID: record.ID, At: record.RecordedAt}
	write.add(historyNamespace("comments", owner, task), string(record.ID), nil, record, event)
	return record, write, write.Err
}

func (l *Local) PrepareTodoistIssue(owner project.ID, task TaskID, reference, reason string) (InboxEntry, TodoistReplicaChange, error) {
	var write TodoistReplicaChange
	draft := InboxDraft{Kind: InboxIntegrationFailure, Message: reason, TaskID: task,
		Provenance: Provenance{Source: SourceExternal, Reference: reference},
		ActionHint: "Inspect project todoist status and use the current sync conflict version to reconcile."}
	checks, err := l.inboxSubjectConditions(owner, draft)
	if err != nil {
		return InboxEntry{}, write, err
	}
	at := l.now().UTC()
	entry := InboxEntry{ID: InboxID(newID()), ProjectID: owner, InboxDraft: draft, Revision: 1, CreatedAt: at, UpdatedAt: at}
	change, event, err := inboxWrite(entry, "inbox.created")
	if err != nil {
		return InboxEntry{}, write, err
	}
	write.Conditions = append(checks, store.Condition{Namespace: change.Namespace, Key: change.Key})
	write.Changes, write.Events = []store.Change{change}, []store.NewEvent{event}
	return entry, write, nil
}

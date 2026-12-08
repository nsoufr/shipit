package todoist

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"math"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

type Issue struct {
	ID           string              `json:"id"`
	Generation   string              `json:"generation"`
	Version      uint64              `json:"version"`
	Task         tracking.TaskID     `json:"task_id,omitempty"`
	Graph        string              `json:"source_graph,omitempty"`
	TaskRevision uint64              `json:"task_revision,omitempty"`
	Remote       ResourceID          `json:"remote_id,omitempty"`
	Reason       string              `json:"reason"`
	Inbox        tracking.InboxID    `json:"inbox_id,omitempty"`
	Content      *tracking.TaskDraft `json:"observed_content,omitempty"`
	Placement    *placementState     `json:"observed_placement,omitempty"`
	Decision     string              `json:"decision,omitempty"`
}

type syncIssue struct {
	Issue
	Observation jsontext.Value `json:",omitempty"`
}

const (
	conflictContent          = "concurrent task content edits"
	conflictWorkflow         = "remote workflow change"
	conflictInitialPlacement = "initial Todoist placement needs reconciliation"
	conflictLifecycle        = "remote lifecycle or project change"
)

func (row connection) openIssueNamespace() string {
	return "todoist.open-issue." + row.Generation
}

func (row connection) issueNamespace() string {
	return "todoist.issue." + string(row.Project)
}

func taskIssueID(row connection, task tracking.TaskID, reason string) string {
	return string(task) + "." + providerKey(row.Generation, ResourceID(reason))
}

func (b *Backend) issue(row connection, task tracking.Task, remote ResourceID, reason string, observation jsontext.Value, write *tracking.TodoistReplicaChange) error {
	id := taskIssueID(row, task.ID, reason)
	graph, err := b.local.GetTaskRelationships(row.Project, task.ID)
	if err != nil {
		return err
	}
	return b.recordIssue(row, syncIssue{Issue: Issue{ID: id, Task: task.ID, TaskRevision: task.Revision, Graph: graphSource(graph), Remote: remote, Reason: reason}, Observation: observation}, write)
}

func (b *Backend) taskIssue(row connection, task tracking.TaskID, remote ResourceID, reason string, observation jsontext.Value, write *tracking.TodoistReplicaChange) error {
	current, _, checks, err := b.local.TodoistTaskSource(row.Project, task)
	if err != nil {
		return err
	}
	write.Conditions = append(write.Conditions, checks...)
	return b.issue(row, current, remote, reason, observation, write)
}

func (b *Backend) notice(row connection, task tracking.TaskID, key, reason string, write *tracking.TodoistReplicaChange) error {
	id := "notice." + providerKey(row.Generation, ResourceID(key))
	label := "Todoist synchronization needs attention: " + reason
	return b.recordIssue(row, syncIssue{Issue: Issue{ID: id, Task: task, Reason: label}}, write)
}

func (b *Backend) quarantine(row connection, change changeRow, reason string, write *tracking.TodoistReplicaChange) error {
	key := quarantineID(row, change)
	return b.recordIssue(row, syncIssue{Issue: Issue{ID: key, Reason: reason}, Observation: change.Wire}, write)
}

func (b *Backend) recordIssue(row connection, issue syncIssue, write *tracking.TodoistReplicaChange) error {
	ns := row.issueNamespace()
	previous, raw, err := readRow[syncIssue](b.db, ns, issue.ID)
	if err != nil {
		return err
	}
	if raw != nil && previous.Decision != "reconciled" && previous.TaskRevision == issue.TaskRevision && previous.Graph == issue.Graph && previous.Reason == issue.Reason &&
		bytes.Equal(previous.Observation, issue.Observation) {
		return nil
	}
	if previous.Version == math.MaxUint64 {
		return store.ErrCorrupt
	}
	issue.Version, issue.Generation, issue.Inbox = previous.Version+1, row.Generation, previous.Inbox
	if issue.Inbox == "" {
		inbox, material, err := b.local.PrepareTodoistIssue(row.Project, issue.Task, "todoist:conflict:"+issue.ID, issue.Reason)
		if err != nil {
			return err
		}
		issue.Inbox = inbox.ID
		write.Conditions = append(write.Conditions, material.Conditions...)
		write.Changes = append(write.Changes, material.Changes...)
		write.Events = append(write.Events, material.Events...)
	}
	write.Put(ns, issue.ID, issue)
	write.Put(row.openIssueNamespace(), issue.ID, true)
	write.Conditions = append(write.Conditions, store.Condition{Namespace: ns, Key: issue.ID, Expected: raw})
	return nil
}

func (b *Backend) taskBlocked(row connection, task tracking.TaskID, creation bool) (bool, error) {
	var blocked bool
	err := b.db.ReadRecords(func(view store.RecordView) error {
		if creation {
			rows, err := view.Scan(row.unresolvedNamespace(), "", 1)
			if err != nil || len(rows) != 0 {
				blocked = len(rows) != 0
				return err
			}
		}
		for _, reason := range []string{conflictContent, conflictWorkflow, conflictInitialPlacement, conflictLifecycle, "native hierarchy blocks phase projection", "remote task visibility is unresolved"} {
			key := taskIssueID(row, task, reason)
			issue, raw, err := readRow[syncIssue](view, row.issueNamespace(), key)
			if err != nil {
				return err
			}
			if raw != nil && (issue.Decision == "" || issue.Decision == "acknowledge") {
				blocked = true
				return nil
			}
		}
		return nil
	})
	return blocked, err
}

func (b *Backend) Issues(owner project.ID, after string) ([]Issue, string, error) {
	row, _, err := b.readConnection(owner)
	if err != nil {
		return nil, "", err
	}
	const limit = 20
	items, err := b.db.Scan(row.issueNamespace(), after, limit+1)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1].Key
	}
	result := make([]Issue, 0, len(items))
	// Leave room in the daemon reply for framing and for provider values
	// projected from the stored issues. Continue from the last returned key.
	remaining := maxResponse
	for _, item := range items {
		if len(result) > 0 && len(item.Value) > remaining {
			next = result[len(result)-1].ID
			break
		}
		remaining -= len(item.Value)
		var issue syncIssue
		if json.Unmarshal(item.Value, &issue, json.RejectUnknownMembers(true)) != nil || issue.ID != item.Key {
			return nil, "", store.ErrCorrupt
		}
		if issue.Reason == conflictContent || issue.Reason == conflictWorkflow || issue.Reason == conflictInitialPlacement {
			var remote Task
			if json.Unmarshal(issue.Observation, &remote) != nil || !remote.valid() {
				return nil, "", store.ErrCorrupt
			}
			if issue.Reason == conflictContent {
				draft := draftOf(remote)
				issue.Content = &draft
			} else {
				position := remotePosition(remote)
				issue.Placement = &position
			}
		}
		result = append(result, issue.Issue)
	}
	return result, next, nil
}

func (b *Backend) Resolve(owner project.ID, key string, version uint64, decision string) error {
	if key == "" || version == 0 || decision != "acknowledge" && decision != "adopt-content" && decision != "project-local" {
		return tracking.ErrInvalid
	}
	row, head, err := b.readConnection(owner)
	if err != nil {
		return err
	}
	issue, raw, err := readRow[syncIssue](b.db, row.issueNamespace(), key)
	if err != nil {
		return err
	}
	if raw == nil {
		return tracking.ErrNotFound
	}
	pending := issue.Decision == "" || issue.Reason == conflictInitialPlacement && issue.Decision == "acknowledge" && decision == "project-local"
	if issue.Version != version || !pending || issue.Generation != row.Generation || version == math.MaxUint64 {
		return tracking.ErrConflict
	}
	write := tracking.TodoistReplicaChange{Conditions: []store.Condition{connectionCheck(owner, head),
		{Namespace: row.issueNamespace(), Key: key, Expected: raw}}}
	if issue.TaskRevision != 0 {
		task, graph, checks, err := b.local.TodoistTaskSource(owner, issue.Task)
		if err != nil {
			return err
		}
		if task.Revision != issue.TaskRevision || graphSource(graph) != issue.Graph {
			// The stale decision stays rejected. Refresh the visible conflict
			// against current local authority even if no new provider delta comes.
			issue.TaskRevision, issue.Graph, issue.Version = task.Revision, graphSource(graph), issue.Version+1
			refresh := tracking.TodoistReplicaChange{Conditions: append(write.Conditions, checks...)}
			refresh.Put(row.issueNamespace(), key, issue)
			if err := b.commit(row, "conflict-refresh", refresh); err != nil {
				return err
			}
			return tracking.ErrConflict
		}
		write.Conditions = append(write.Conditions, checks...)
		if decision != "acknowledge" {
			write, err = b.resolveTask(row, issue, task, decision, write)
			if err != nil {
				return err
			}
		}
	} else if decision != "acknowledge" {
		return tracking.ErrInvalid
	}
	issue.Decision, issue.Version = decision, issue.Version+1
	write.Put(row.issueNamespace(), key, issue)
	if decision != "acknowledge" {
		write.Changes = append(write.Changes, store.Change{Namespace: row.openIssueNamespace(), Key: key, Delete: true})
	}

	return b.commit(row, "conflict-resolved", write)
}

func (b *Backend) resolveTask(row connection, issue syncIssue, task tracking.Task, decision string, write tracking.TodoistReplicaChange) (tracking.TodoistReplicaChange, error) {
	if issue.Reason != conflictContent && issue.Reason != conflictWorkflow && issue.Reason != conflictInitialPlacement ||
		decision == "adopt-content" && issue.Reason != conflictContent {
		return write, tracking.ErrInvalid
	}
	link, before, err := b.taskByLocal(row, task.ID)
	if err != nil {
		return write, err
	}
	if !bytes.Equal(link.Latest, issue.Observation) || link.Remote != issue.Remote {
		return write, tracking.ErrConflict
	}
	var remote Task
	if json.Unmarshal(link.Latest, &remote) != nil || !remote.valid() {
		return write, ErrProtocol
	}
	if issue.Reason == conflictContent {
		draft := draftOf(remote)
		if decision == "adopt-content" {
			merged, _, _ := mergeContent(link.Base, localDraft(task), draft, true)
			_, write, err = b.importContent(row, task, merged, write)
			if err != nil {
				return write, err
			}
		}
		link.Base = draft
	} else {
		observed := remotePosition(remote)
		if remote.completed() || remote.Deleted || remote.ProjectID != row.RemoteProject || observed.Parent != link.Position.Parent {
			return write, tracking.ErrInvalid
		}
		link.Position = observed
	}
	if issue.Reason == conflictInitialPlacement {
		if !row.Ready || row.Invalid || row.Pending != "" {
			return write, tracking.ErrConflict
		}
		holdKey := string(task.ID)
		write.Conditions = append(write.Conditions,
			store.Condition{Namespace: tracking.TodoistPlacementHoldNamespace, Key: holdKey, Expected: []byte(row.Generation)},
			store.Condition{Namespace: row.openIssueNamespace(), Key: taskIssueID(row, task.ID, conflictLifecycle)})
		write.Changes = append(write.Changes, store.Change{Namespace: tracking.TodoistPlacementHoldNamespace, Key: holdKey, Delete: true})
	}
	err = b.bindIdentity(row, "task", string(task.ID), link.Remote, link, before, &write)
	return write, err
}

type IssuePage struct {
	Issues []Issue `json:"issues"`
	Next   string  `json:"next_cursor,omitempty"`
}

func quarantineID(row connection, change changeRow) string {
	return "pending." + providerKey(row.Generation, ResourceID(change.Kind+"\x00"+string(change.Wire)))
}

func (b *Backend) retireIssue(row connection, key string, write *tracking.TodoistReplicaChange) error {
	ns := row.issueNamespace()
	issue, raw, err := readRow[syncIssue](b.db, ns, key)
	if err != nil || raw == nil || issue.Decision != "" && issue.Decision != "acknowledge" {
		return err
	}
	issue.Decision = "reconciled"
	write.Conditions = append(write.Conditions, store.Condition{Namespace: ns, Key: key, Expected: raw})
	write.Put(ns, key, issue)
	write.Changes = append(write.Changes, store.Change{Namespace: row.openIssueNamespace(), Key: key, Delete: true})
	return nil
}

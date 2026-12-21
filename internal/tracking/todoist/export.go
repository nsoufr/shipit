package todoist

import (
	"context"
	"encoding/base32"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func (b *Backend) export(ctx context.Context, client *Client, row connection, raw []byte) error {
	if row.Blocked != "" {
		return b.finishScan(raw, row)
	}
	cursor := row.ScanCursor
	if cursor == startScan {
		cursor = ""
	}
	page, err := b.local.ListTasks(row.Project, tracking.PageRequest{Cursor: cursor, Limit: 1})
	if err != nil {
		return err
	}
	if len(page.Items) == 0 {
		return b.finishScan(raw, row)
	}
	task, relationships, checks, err := b.local.TodoistTaskSource(row.Project, page.Items[0].ID)
	if err != nil {
		return err
	}
	link, _, err := b.taskByLocal(row, task.ID)
	if err != nil {
		return err
	}
	if link.Remote != "" {
		handled, err := b.reconcileDeferred(ctx, client, row, raw, link)
		if err != nil || handled {
			return err
		}
	}
	planned, err := b.exportTask(ctx, client, row, raw, task, relationships, link, checks)
	if err != nil || planned {
		return err
	}
	if link.Remote != "" {
		planned, err = b.exportNotes(row, raw, task, relationships, link, checks)
		if err != nil || planned {
			return err
		}
	}
	if page.NextCursor == "" {
		return b.finishScan(raw, row)
	}
	row.ScanCursor, row.CommentCursor = page.NextCursor, ""
	return b.saveConnection(raw, row, "scan-checkpoint")
}

func (b *Backend) parentLabel(row connection, parent tracking.TaskID) (string, error) {
	if parent == "" {
		return "", nil
	}
	binding, _, err := b.taskByLocal(row, parent)
	if err != nil || binding.Remote == "" {
		return "", err
	}
	// Todoist caps label names at 60 characters. Do not truncate an opaque
	// identity or silently drop an unrepresentable relationship.
	label := parentNamespace + "v1-" + strings.ToLower(base32ID(binding.Remote))
	if len(label) > 60 {
		return "", ErrUnsupported
	}
	return label, nil
}

var base32Encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

func base32ID(id ResourceID) string {
	// Base32 retains case-sensitive bytes without using case-sensitive labels.
	return base32Encoding.EncodeToString([]byte(id))
}

func (b *Backend) exportTask(ctx context.Context, client *Client, row connection, raw []byte, task tracking.Task,
	graph tracking.TaskRelationships, binding taskBinding, checks []store.Condition) (bool, error) {
	hold, err := b.db.Get(tracking.TodoistPlacementHoldNamespace, string(task.ID))
	if err != nil {
		return false, err
	}
	if hold != nil {
		write := tracking.TodoistReplicaChange{Conditions: append(checks, connectionCheck(row.Project, raw))}
		if binding.Remote == "" {
			err = b.notice(row, task.ID, "initial-placement-held:"+string(task.ID),
				"held task has no identity on this binding; review its original Todoist placement", &write)
		} else {
			err = b.issue(row, task, binding.Remote, conflictInitialPlacement, binding.Latest, &write)
		}
		if err != nil {
			return false, err
		}
		if len(write.Changes) == 0 {
			return false, nil
		}
		return true, b.commit(row, "initial-placement-held", write)
	}
	blocked, err := b.taskBlocked(row, task.ID, binding.Local == "")
	if err != nil || blocked {
		return false, err
	}
	if !row.hasPhase(task.Phase) {
		return false, nil
	}
	draft := localDraft(task)
	projection := Position{Phase: task.Phase, Status: task.Status}
	desired := placementState{Project: row.RemoteProject, Section: row.Sections[task.Phase], Status: task.Status}
	op := operation{Task: task.ID, Revision: task.Revision, Source: graphSource(graph), Baseline: draft, Position: desired}
	managedParent, err := b.parentLabel(row, graph.ParentID)
	if err != nil && !errors.Is(err, ErrUnsupported) {
		return false, err
	}
	if binding.Local == "" {

		if errors.Is(err, ErrUnsupported) {
			return true, b.markTaskGap(row, raw, task, binding, "native hierarchy blocks phase projection", checks)
		}
		if graph.ParentID != "" && managedParent == "" {
			return false, nil
		}
		label := statusLabel(task.Status)
		if label == "" {
			return true, b.markTaskGap(row, raw, task, binding, GapStatusUnsupported.Error(), checks)
		}
		labels := append(slices.Clone(draft.Labels), label)
		if managedParent != "" {
			labels = append(labels, managedParent)
			op.Position.ManagedParent = managedParent + "\x00"
		}
		cmd, err := AddTask(OperationID(newUUID()), TempID(newUUID()),
			Location{Project: Existing(row.RemoteProject), Section: Existing(desired.Section)},
			TaskFields{Content: &draft.Title, Description: &draft.Description, Priority: &draft.Priority, Labels: &labels})
		if err != nil {
			return false, err
		}
		return true, b.plan(row, raw, op, checks, cmd)
	}
	if binding.Position.Parent != "" {
		desired.Parent = binding.Position.Parent
	}
	if binding.Managed && managedParent != "" {
		desired.ManagedParent = managedParent + "\x00"
	}
	if !binding.Managed {
		desired.ManagedParent = binding.Position.ManagedParent
	}
	if binding.Position.Completed || binding.Position.Deleted {
		return true, b.markTaskGap(row, raw, task, binding, conflictLifecycle, checks)
	}
	if errors.Is(err, ErrUnsupported) {
		return true, b.markTaskGap(row, raw, task, binding, "native hierarchy blocks phase projection", checks)
	}
	if binding.Managed && graph.ParentID != "" && managedParent == "" {
		return false, nil
	}
	if compareDraft(binding.Base, draft) && binding.Position.Section == desired.Section &&
		binding.Position.Status == desired.Status && binding.Position.ManagedParent == desired.ManagedParent {
		return false, nil
	}

	observed, wire, err := client.currentTask(ctx, binding.Remote)
	if err != nil {
		var status *HTTPError
		if errors.As(err, &status) && status.Status == http.StatusNotFound {
			return true, b.markTaskGap(row, raw, task, binding, "remote task visibility is unresolved", checks)
		}
		return false, err
	}
	position := remotePosition(observed)
	remoteDraft := draftOf(observed)
	if position != binding.Position || !compareDraft(remoteDraft, binding.Base) {
		h := resourceIdentity{ID: observed.ID, Project: observed.ProjectID, Parent: observed.ParentID, Deleted: &observed.Deleted}
		write, err := b.observeTask(row, h, wire)
		if err != nil {
			return false, err
		}
		write.Conditions = append(write.Conditions, connectionCheck(row.Project, raw))
		return true, b.commit(row, "prewrite-observation", write)
	}

	var parent *Task
	if observed.ParentID != "" {
		p, err := client.GetTask(ctx, observed.ParentID)
		if err != nil {
			return false, err
		}
		parent = &p
	}
	sections := PhaseSections{project: row.RemoteProject, byPhase: row.Sections}
	patch, err := sections.Project(observed, parent, projection)
	if err != nil {
		return true, b.markTaskGap(row, raw, task, binding, "native hierarchy blocks phase projection", checks)
	}

	target := Existing(binding.Remote)
	var commands []Command
	if patch.SectionID != "" {
		items, err := client.ListTasks(ctx, row.RemoteProject)
		if err != nil {
			return false, err
		}
		for _, item := range items {
			if item.ParentID == binding.Remote {
				return true, b.markTaskGap(row, raw, task, binding, "native hierarchy blocks phase projection", checks)
			}
		}
		cmd, err := MoveTask(OperationID(newUUID()), target, Location{Section: Existing(patch.SectionID)})
		if err != nil {
			return false, err
		}
		commands = append(commands, cmd)
	}
	fields := contentFields(draft, remoteDraft)
	if fields.Labels != nil || patch.Labels != nil || desired.ManagedParent != position.ManagedParent {
		stack := observed.Labels
		if patch.Labels != nil {
			stack = patch.Labels
		}
		labels := append(slices.Clone(draft.Labels), selectManagedLabels(stack, binding.Managed)...)
		if binding.Managed && managedParent != "" {
			labels = append(labels, managedParent)
		}
		fields.Labels = &labels
	}
	if fields != (TaskFields{}) {
		cmd, err := UpdateTask(OperationID(newUUID()), target, fields)
		if err != nil {
			return false, err
		}
		commands = append(commands, cmd)
	}
	if len(commands) == 0 {
		return false, nil
	}
	// Existing native tasks can report a null section; their parent's section
	// is used for projection but their physical placement remains unchanged.
	desired.Section = observed.SectionID
	if patch.SectionID != "" {
		desired.Section = patch.SectionID
	}
	op.Position = desired
	op.Before = &writeObservation{Task: binding.Remote, Content: remoteDraft, Position: position}
	return true, b.plan(row, raw, op, checks, commands...)
}

func contentFields(local, remote tracking.TaskDraft) TaskFields {
	var fields TaskFields
	if local.Title != remote.Title {
		fields.Content = &local.Title
	}
	if local.Description != remote.Description {
		fields.Description = &local.Description
	}
	if local.Priority != remote.Priority {
		fields.Priority = &local.Priority
	}
	if !slices.Equal(local.Labels, remote.Labels) {
		fields.Labels = &local.Labels
	}
	return fields
}

func selectManagedLabels(labels []string, managed bool) []string {
	var result []string
	for _, label := range labels {
		lower := strings.ToLower(label)
		if strings.HasPrefix(lower, statusNamespace) || !managed && strings.HasPrefix(lower, parentNamespace) {
			result = append(result, label)
		}
	}
	return result
}

func (c *Client) currentTask(ctx context.Context, id ResourceID) (Task, jsontext.Value, error) {
	data, err := c.request(ctx, http.MethodGet, "tasks", id, nil, "")
	if err != nil {
		return Task{}, nil, err
	}
	var task Task
	if json.Unmarshal(data, &task) != nil || !task.valid() || task.ID != id {
		return Task{}, nil, ErrProtocol
	}
	return task, data, nil
}

func (b *Backend) markTaskGap(row connection, raw []byte, task tracking.Task, binding taskBinding, reason string, checks []store.Condition) error {
	write := tracking.TodoistReplicaChange{Conditions: append(checks, connectionCheck(row.Project, raw))}
	if err := b.issue(row, task, binding.Remote, reason, binding.Latest, &write); err != nil {
		return err
	}
	return b.commit(row, "projection-gap", write)
}

func (b *Backend) exportNotes(row connection, raw []byte, task tracking.Task, graph tracking.TaskRelationships,
	binding taskBinding, checks []store.Condition) (bool, error) {
	unresolved, err := b.unresolved(row)
	if err != nil || unresolved {
		return false, err
	}
	blocked, err := b.taskBlocked(row, task.ID, false)
	if err != nil || blocked {
		return false, err
	}
	page, err := b.local.ListComments(row.Project, task.ID, tracking.PageRequest{Cursor: row.CommentCursor, Limit: 10})
	if err != nil {
		return false, err
	}

	for _, comment := range page.Items {
		id, _, err := readRow[ResourceID](b.db, row.bindingNamespace("note"), string(comment.ID))
		if err != nil {
			return false, err
		}
		if id != "" {
			continue
		}
		original, _, err := readRow[tracking.CommentID](b.db, row.bindingNamespace("note-version"), string(comment.ID))
		if err != nil {
			return false, err
		}
		if original != "" {
			continue
		}
		cmd, err := AddComment(OperationID(newUUID()), TempID(newUUID()), CommentTarget{Task: Existing(binding.Remote)}, comment.Body)
		if err != nil {
			return false, err
		}
		op := operation{Task: task.ID, Comment: comment.ID, Revision: task.Revision, Source: graphSource(graph), Body: comment.Body}
		return true, b.plan(row, raw, op, checks, cmd)
	}
	if page.NextCursor != "" {
		row.CommentCursor = page.NextCursor
		row.NextAt = time.Time{}
		return true, b.saveConnection(raw, row, "comment-scan-checkpoint")
	}
	return false, nil
}

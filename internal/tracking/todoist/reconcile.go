package todoist

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

type changeRow struct {
	Kind string
	Wire jsontext.Value
}

type pendingChanges struct {
	Generation string
	Count      int
	Next       int
}

type resourceIdentity struct {
	ID      ResourceID `json:"id"`
	Project ResourceID `json:"project_id"`
	Item    ResourceID `json:"item_id"`
	Parent  ResourceID `json:"parent_id"`
	Deleted *bool      `json:"is_deleted"`
}

func identity(raw jsontext.Value) (resourceIdentity, error) {
	var id resourceIdentity
	if json.Unmarshal(raw, &id) != nil || !id.ID.valid() || id.Deleted == nil || !optionalID(id.Project) ||
		!optionalID(id.Item) || !optionalID(id.Parent) {
		return resourceIdentity{}, ErrProtocol
	}
	return id, nil
}

func (b *Backend) reconcile(ctx context.Context, client *Client, row connection, raw []byte) error {
	switch {
	case row.Mapping != nil:
		return b.mapCreation(ctx, client, row, raw)
	case row.Active != "":
		return b.dispatchOperation(ctx, client, row, raw)
	case row.Invalid:
		return b.recheckBinding(ctx, client, row, raw)
	case row.Pending != "":
		return b.applyPending(row, raw)
	case row.Reading || row.ScanCursor == "":
		if row.Blocked != "" {
			if handled, err := b.observeFencedOperation(ctx, client, row, raw); handled || err != nil {
				return err
			}
		}
		changes, err := client.changes(ctx, row.Token)
		if err != nil {
			return err
		}
		return b.stageChanges(row, raw, changes)
	default:
		return b.export(ctx, client, row, raw)
	}
}

func (b *Backend) stageChanges(row connection, raw []byte, change delta) error {
	// Validate identities across all returned rows before advancing the token.
	// Notes have no project field and can enter this project only via a known
	// owner item. Skip notes explicitly associated with unrelated projects.
	var pendingRows []changeRow
	items := make(map[ResourceID]resourceIdentity)
	itemData := make(map[ResourceID]jsontext.Value)
	boundSections := sectionIDs(row)
	for kind, records := range map[string][]jsontext.Value{"project": change.Projects, "section": change.Sections} {
		seen := make(map[ResourceID]bool)
		for _, record := range records {
			id, err := identity(record)
			if err != nil || seen[id.ID] {
				return ErrProtocol
			}
			seen[id.ID] = true
			if kind == "project" && id.ID == row.RemoteProject || kind == "section" && slices.Contains(boundSections, id.ID) {
				pendingRows = append(pendingRows, changeRow{kind, record})
			}
		}
	}
	for _, wire := range change.Tasks {
		id, err := identity(wire)
		if err != nil || items[id.ID].ID != "" || id.Project == "" && !*id.Deleted {
			return ErrProtocol
		}
		items[id.ID], itemData[id.ID] = id, wire
	}
	// Order incoming parents before children even if provider response order
	// differs. A cycle is invalid and leaves the old token available for retry.
	order := make(map[ResourceID]uint8)
	var visit func(ResourceID) error
	visit = func(id ResourceID) error {
		switch order[id] {
		case 1:
			return ErrProtocol
		case 2:
			return nil
		}
		order[id] = 1
		info := items[id]
		if info.Parent != "" && items[info.Parent].ID != "" {
			if err := visit(info.Parent); err != nil {
				return err
			}
		}
		if info.Project == row.RemoteProject {
			pendingRows = append(pendingRows, changeRow{"task", itemData[id]})
		} else {
			local, _, err := b.taskByRemote(row, id)
			if err != nil {
				return err
			}
			_, indexed, err := readRow[ResourceID](b.db, row.deferredTaskIndex(), providerKey("", id))
			if err != nil {
				return err
			}
			if local.Local != "" || indexed != nil {
				// Preserve lifecycle evidence for a known identity. Do not retain
				// another project's task content in this replica.
				lifecycle, _ := json.Marshal(resourceIdentity{ID: id, Project: info.Project, Deleted: info.Deleted})
				pendingRows = append(pendingRows, changeRow{"task", lifecycle})
			}
		}
		order[id] = 2
		return nil
	}
	ids := make([]ResourceID, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := visit(id); err != nil {
			return err
		}
	}
	notes := make(map[ResourceID]bool)
	for _, wire := range change.Notes {
		id, err := identity(wire)
		if err != nil || notes[id.ID] || id.Item == "" && !*id.Deleted {
			return ErrProtocol
		}
		notes[id.ID] = true
		if info := items[id.Item]; info.Project != "" {
			if info.Project == row.RemoteProject {
				pendingRows = append(pendingRows, changeRow{"note", wire})
			}
			continue
		}
		local, _, err := b.taskByRemote(row, id.Item)
		if err != nil {
			return err
		}
		if local.Local != "" {
			pendingRows = append(pendingRows, changeRow{"note", wire})
			continue
		}
		if id.Item == "" {
			prior, _, err := readRow[noteBinding](b.db, row.identityNamespace("note"), providerKey("", id.ID))
			if err != nil {
				return err
			}
			if prior.Local != "" {
				pendingRows = append(pendingRows, changeRow{"note", wire})
			}
			continue
		}
		// Keep the unresolved ownership reference, without storing another
		// project's body. The recorded gap can be checked via the owner ID.
		if id.Project == "" {
			ref, _ := json.Marshal(id) // Only validated strings and the lifecycle boolean.
			pendingRows = append(pendingRows, changeRow{"note-owner", ref})
		}
	}

	row.Token, row.LastRead, row.Reading = change.Token, b.now().UTC(), false
	row.ScanCursor = startScan
	row.State, row.Problem = pending, ""
	if len(pendingRows) == 0 {
		return b.saveConnection(raw, row, "read-checkpoint")
	}
	row.Pending = newUUID()
	write := tracking.TodoistReplicaChange{Conditions: []store.Condition{connectionCheck(row.Project, raw),
		{Namespace: row.pendingNamespace(), Key: row.Pending}}}
	write.Put(row.pendingNamespace(), row.Pending, pendingChanges{Generation: row.Generation, Count: len(pendingRows)})
	for i, record := range pendingRows {
		write.Put(row.pendingNamespace(), pendingKey(row.Pending, i), record)
	}
	write.Put(connectionRecords, string(row.Project), row)
	return b.commit(row, "read-staged", write)
}

func sectionIDs(row connection) []ResourceID {
	ids := make([]ResourceID, 0, len(row.Sections))
	for phase, id := range row.Sections {
		if row.hasPhase(phase) {
			ids = append(ids, id)
		}
	}
	return ids
}

func pendingKey(batch string, index int) string {
	return batch + "." + strconv.Itoa(index)
}

func (row connection) pendingNamespace() string {
	return "todoist.pending." + string(row.Project)
}

func (b *Backend) applyPending(row connection, raw []byte) error {
	work, before, err := readRow[pendingChanges](b.db, row.pendingNamespace(), row.Pending)
	if err != nil {
		return err
	}
	if before == nil || work.Generation != row.Generation || work.Next < 0 || work.Next >= work.Count {
		return store.ErrCorrupt
	}
	itemKey := pendingKey(row.Pending, work.Next)
	record, itemBefore, err := readRow[changeRow](b.db, row.pendingNamespace(), itemKey)
	if err != nil {
		return err
	}
	if itemBefore == nil {
		return store.ErrCorrupt
	}
	write, err := b.processRemote(row, record)
	if err != nil {
		if !errors.Is(err, ErrProtocol) && !errors.Is(err, tracking.ErrInvalid) && !errors.Is(err, GapBinding) {
			return err
		}
		if errors.Is(err, GapBinding) {
			row.Invalid = true
		}
		write = tracking.TodoistReplicaChange{}
		if err := b.quarantine(row, record, "unprocessed provider change", &write); err != nil {
			return err
		}
	}
	if record.Kind == "task" {
		// Clear stale deferred work even when the newer scoped observation
		// was quarantined. A replacement can register a new parent below.
		info, _ := identity(record.Wire) // Validated when the delta was staged.
		var superseded tracking.TodoistReplicaChange
		if err := b.supersedeDeferredTask(row, info.ID, record.Wire, &superseded); err != nil {
			return err
		}
		write.Conditions = append(superseded.Conditions, write.Conditions...)
		write.Changes = append(superseded.Changes, write.Changes...)
	}
	key := row.Pending
	work.Next++
	if work.Next == work.Count {
		row.Pending = ""
		write.Changes = append(write.Changes, store.Change{Namespace: row.pendingNamespace(), Key: key, Delete: true})
	} else {
		write.Put(row.pendingNamespace(), key, work)
	}
	write.Put(connectionRecords, string(row.Project), row)
	write.Changes = append(write.Changes, store.Change{Namespace: row.pendingNamespace(), Key: itemKey, Delete: true})
	write.Conditions = append(write.Conditions, connectionCheck(row.Project, raw),
		store.Condition{Namespace: row.pendingNamespace(), Key: itemKey, Expected: itemBefore},
		store.Condition{Namespace: row.pendingNamespace(), Key: key, Expected: before})
	return b.commit(row, "read-applied", write)
}

func (b *Backend) processRemote(row connection, record changeRow) (tracking.TodoistReplicaChange, error) {
	id, err := identity(record.Wire)
	if err != nil {
		return tracking.TodoistReplicaChange{}, err
	}
	switch record.Kind {
	case "task":
		return b.observeTask(row, id, record.Wire)
	case "note":
		return b.observeNote(row, id, record.Wire)
	case "project", "section":
		return b.observeBinding(row, record.Kind, id, record.Wire)
	case "note-owner":
		var write tracking.TodoistReplicaChange
		err := b.deferChange(row, id.Item, id.ID, record, "", &write)
		return write, err
	default:
		return tracking.TodoistReplicaChange{}, ErrProtocol
	}
}

func (b *Backend) observeBinding(row connection, kind string, id resourceIdentity, raw jsontext.Value) (tracking.TodoistReplicaChange, error) {
	var write tracking.TodoistReplicaChange
	if kind == "project" {
		var remote Project
		if json.Unmarshal(raw, &remote) != nil || !remote.valid() || remote.Archived || remote.Deleted {
			return write, GapBinding
		}
		return write, nil
	}
	var remote Section
	if json.Unmarshal(raw, &remote) != nil || !remote.valid() || remote.Archived || remote.Deleted || remote.ProjectID != row.RemoteProject {
		return write, GapBinding
	}
	for phase, section := range row.Sections {
		if section == id.ID && remote.Name != PhaseSectionName(phase) {
			return write, GapBinding
		}
	}
	return write, nil
}

const parentNamespace = "shipit-parent-"

func userLabels(labels []string) []string {
	result := make([]string, 0, len(labels))
	for _, name := range labels {
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, statusNamespace) && !strings.HasPrefix(lower, parentNamespace) {
			result = append(result, name)
		}
	}
	return result
}

func draftOf(t Task) tracking.TaskDraft {
	priority, _ := t.TrackingPriority()
	return tracking.TaskDraft{Title: t.Content, Description: t.Description, Priority: priority, Labels: userLabels(t.Labels)}
}

func localDraft(t tracking.Task) tracking.TaskDraft {
	return tracking.TaskDraft{Title: t.Title, Description: t.Description, Priority: t.Priority, Labels: userLabels(t.Labels)}
}

func compareDraft(a, b tracking.TaskDraft) bool {
	return a.Title == b.Title && a.Description == b.Description && a.Priority == b.Priority && slices.Equal(a.Labels, b.Labels)
}

func remotePosition(t Task) placementState {
	status, err := managedStatus(t.Labels)
	p := placementState{Project: t.ProjectID, Parent: t.ParentID, Section: t.SectionID, Status: status, Completed: t.completed(), Deleted: t.Deleted}
	for _, label := range t.Labels {
		if strings.HasPrefix(strings.ToLower(label), parentNamespace) {
			p.ManagedParent += label + "\x00"
		}
	}
	if err != nil {
		p.Gap = err.Error()
	}
	return p
}

func (b *Backend) observeTask(row connection, info resourceIdentity, raw jsontext.Value) (tracking.TodoistReplicaChange, error) {
	var write tracking.TodoistReplicaChange
	link, previous, err := b.taskByRemote(row, info.ID)
	if err != nil {
		return write, err
	}
	if *info.Deleted || info.Project != row.RemoteProject {
		if link.Local != "" {
			err := b.taskIssue(row, link.Local, info.ID, conflictLifecycle, raw, &write)
			return write, err
		}
		if !*info.Deleted {
			err = b.quarantine(row, changeRow{"task", raw}, "deferred task moved outside the bound project", &write)
		}
		return write, err
	}
	var remote Task
	if json.Unmarshal(raw, &remote) != nil || !remote.valid() {
		return write, ErrProtocol
	}
	draft, position := draftOf(remote), remotePosition(remote)
	if link.Local == "" {
		return b.intakeTask(row, remote, draft, position, raw)
	}
	task, _, taskChecks, err := b.local.TodoistTaskSource(row.Project, link.Local)
	hold, holdErr := b.db.Get(tracking.TodoistPlacementHoldNamespace, string(link.Local))
	if err := errors.Join(err, holdErr); err != nil {
		return write, err
	}
	write.Conditions = append(write.Conditions, taskChecks...)
	merged, base, conflict := mergeContent(link.Base, localDraft(task), draft, false)
	if !compareDraft(merged, localDraft(task)) {
		task, write, err = b.importContent(row, task, merged, write)
		if err != nil {
			return write, err
		}
	}
	if hold != nil {
		write.Conditions = append(write.Conditions, store.Condition{
			Namespace: tracking.TodoistPlacementHoldNamespace, Key: string(task.ID), Expected: hold})
		write.Changes = append(write.Changes, placementHold(row, task.ID))
	} else if position != link.Position && (link.Prewrite == nil || *link.Prewrite != position) {
		if err := b.issue(row, task, link.Remote, conflictWorkflow, raw, &write); err != nil {
			return write, err
		}
	}
	if conflict {
		if err := b.issue(row, task, link.Remote, conflictContent, raw, &write); err != nil {
			return write, err
		}
	}
	if position == link.Position {
		if err := b.retireIssue(row, taskIssueID(row, task.ID, conflictWorkflow), &write); err != nil {
			return write, err
		}
		link.Prewrite = nil
	}
	link.Base = base
	if link.First == nil {
		link.First = raw
	}
	link.Latest = raw
	err = b.bindIdentity(row, "task", string(link.Local), info.ID, link, previous, &write)
	return write, err
}

func (b *Backend) importContent(row connection, task tracking.Task, draft tracking.TaskDraft, write tracking.TodoistReplicaChange) (tracking.Task, tracking.TodoistReplicaChange, error) {
	// Preserve any local fields in reserved provider namespaces without
	// allowing them to control the remote representation.
	for _, label := range task.Labels {
		if len(userLabels([]string{label})) == 0 {
			draft.Labels = append(draft.Labels, label)
		}
	}
	updated, material, err := b.local.PrepareTodoistTask(row.Project, task.ID, task.Revision, draft, "", tracking.Task{})
	write.Changes = append(write.Changes, material.Changes...)
	write.Events = append(write.Events, material.Events...)
	return updated, write, err
}

func (b *Backend) intakeTask(row connection, remote Task, draft tracking.TaskDraft, position placementState, raw jsontext.Value) (tracking.TodoistReplicaChange, error) {
	var write tracking.TodoistReplicaChange
	if blocked, err := b.unresolved(row); blocked || err != nil {
		if err != nil {
			return write, err
		}
		err := b.quarantine(row, changeRow{"task", raw}, "provider identity may belong to an uncertain create", &write)
		return write, err
	}
	var parent tracking.TaskID
	section := position.Section
	if remote.ParentID != "" {
		link, _, err := b.taskByRemote(row, remote.ParentID)
		if err != nil {
			return write, err
		}
		if link.Local == "" {
			err := b.deferChange(row, remote.ParentID, remote.ID, changeRow{"task", raw}, "native parent identity is unresolved", &write)
			return write, err
		}
		parent = link.Local
		if section == "" {
			section, err = b.nativeIntakeSection(row, link)
			if err != nil {
				return write, err
			}
		}
	}
	first := row.firstPhase()
	task, write, err := b.local.PrepareTodoistTask(row.Project, "", 0, draft, parent,
		tracking.Task{Phase: first, Status: tracking.StatusQueued, FlowCard: row.FlowCard})
	if err != nil {
		return write, err
	}
	if section != "" && section != row.Sections[first] {
		// Record the eligibility gate in the same transaction as the task.
		// The first export presents the issue once the task and graph exist.
		write.Changes = append(write.Changes, placementHold(row, task.ID))
	}
	link := taskBinding{Local: task.ID, Remote: remote.ID, First: raw, Latest: raw, Base: draft, Position: position}
	err = b.bindIdentity(row, "task", string(task.ID), remote.ID, link, nil, &write)
	return write, err
}

// A rebind must observe the held task under its newly verified generation
// before an old item can be reconciled against that connection.
func placementHold(row connection, task tracking.TaskID) store.Change {
	return store.Change{Namespace: tracking.TodoistPlacementHoldNamespace, Key: string(task), Value: []byte(row.Generation)}
}

// Only provider-native placement can supply an inherited section. Local
// relationships may have been independently edited since the original intake.
func (b *Backend) nativeIntakeSection(row connection, link taskBinding) (ResourceID, error) {
	seen := make(map[ResourceID]bool)
	for link.Local != "" && link.Position.Project == row.RemoteProject {
		section, parent := link.Position.Section, link.Position.Parent
		if link.Latest != nil {
			var observed Task
			if json.Unmarshal(link.Latest, &observed) != nil || !observed.valid() ||
				observed.ID != link.Remote || observed.ProjectID != row.RemoteProject || observed.ParentID != link.Position.Parent {
				return "", ErrProtocol
			}
			section, parent = observed.SectionID, observed.ParentID
		}
		if section != "" || parent == "" {
			return section, nil
		}
		if seen[link.Remote] {
			return "", ErrProtocol
		}
		seen[link.Remote] = true
		next, _, err := b.taskByRemote(row, parent)
		if err != nil {
			return "", err
		}
		link = next
	}
	return "", ErrProtocol
}

func (b *Backend) observeNote(row connection, info resourceIdentity, raw jsontext.Value) (tracking.TodoistReplicaChange, error) {
	var write tracking.TodoistReplicaChange
	blocked, err := b.unresolved(row)
	if err != nil {
		return write, err
	}
	prior, before, err := readRow[noteBinding](b.db, row.identityNamespace("note"), providerKey("", info.ID))
	if err != nil {
		return write, err
	}
	if *info.Deleted {
		if prior.Local != "" && !bytes.Equal(prior.Latest, raw) {
			prior.Latest = raw
			err := b.bindIdentity(row, "note", string(prior.Local), info.ID, prior, before, &write)
			return write, err
		}
		return write, nil
	}
	task, _, err := b.taskByRemote(row, info.Item)
	if err != nil {
		return write, err
	}
	if task.Local == "" {
		err := b.deferChange(row, info.Item, info.ID, changeRow{"note", raw}, "comment owner is unresolved", &write)
		return write, err
	}
	if prior.Local != "" && (prior.LocalTask != task.Local || prior.RemoteTask != info.Item) {
		return write, ErrProtocol
	}
	if prior.Local == "" && blocked {
		err := b.quarantine(row, changeRow{"note", raw}, "comment identity may belong to an uncertain create", &write)
		return write, err
	}

	var note Comment
	if json.Unmarshal(raw, &note) != nil || !note.valid() || note.Content == nil || !optionalID(note.PostedBy) {
		return write, ErrProtocol
	}
	if prior.Local == "" || prior.Body != *note.Content {
		comment, material, err := b.local.PrepareTodoistComment(row.Project, task.Local,
			tracking.CommentDraft{Body: *note.Content, Provenance: note.Provenance()})
		if err != nil {
			return write, err
		}
		write = material
		if prior.Local == "" {
			prior.Local, prior.LocalTask, prior.Remote, prior.RemoteTask = comment.ID, task.Local, info.ID, info.Item
		} else {
			// Mark additional versions as observed, so they cannot be echoed as
			// new provider comments.
			write.Put(row.bindingNamespace("note-version"), string(comment.ID), prior.Local)
		}
		prior.Body = comment.Body
	}
	if prior.Original == nil {
		prior.Original = raw
	}
	prior.Latest = raw
	err = b.bindIdentity(row, "note", string(prior.Local), info.ID, prior, before, &write)
	return write, err
}

func mergeContent(base, local, remote tracking.TaskDraft, adoptRemote bool) (tracking.TaskDraft, tracking.TaskDraft, bool) {
	result, next := local, base
	conflict := false
	mergeValue(base.Title, local.Title, remote.Title, &result.Title, &next.Title, &conflict, adoptRemote)
	mergeValue(base.Description, local.Description, remote.Description, &result.Description, &next.Description, &conflict, adoptRemote)
	mergeValue(base.Priority, local.Priority, remote.Priority, &result.Priority, &next.Priority, &conflict, adoptRemote)
	switch {
	case slices.Equal(local.Labels, remote.Labels), slices.Equal(local.Labels, base.Labels):
		result.Labels, next.Labels = remote.Labels, remote.Labels
	case !slices.Equal(remote.Labels, base.Labels):
		conflict = true
		if adoptRemote {
			result.Labels = remote.Labels
		}
	}
	return result, next, conflict
}

func mergeValue[T comparable](base, local, remote T, result, next *T, conflict *bool, adoptRemote bool) {
	switch {
	case local == remote, local == base:
		*result, *next = remote, remote
	case remote != base:
		*conflict = true
		if adoptRemote {
			*result = remote
		}
	}
}

func (b *Backend) unresolved(row connection) (bool, error) {
	rows, err := b.db.Scan(row.unresolvedNamespace(), "", 1)
	return len(rows) != 0, err
}

const startScan = "start"

func (b *Backend) finishScan(raw []byte, row connection) error {
	row.ScanCursor, row.CommentCursor = "", ""
	row.State, row.Problem, row.NextAt = confirmed, "", b.now().UTC().Add(pollInterval)
	var open, unresolved []store.Record
	err := b.db.ReadRecords(func(view store.RecordView) error {
		var conflictErr, identityErr error
		open, conflictErr = view.Scan(row.openIssueNamespace(), "", 1)
		unresolved, identityErr = view.Scan(row.unresolvedNamespace(), "", 1)
		return errors.Join(conflictErr, identityErr)
	})
	if err != nil {
		return err
	}
	if len(open) != 0 {
		row.State, row.Problem = failed, "reconciliation-conflict"
	}
	if len(unresolved) != 0 {
		row.State, row.Problem = uncertain, "unresolved-creation"
	}
	if row.Blocked != "" {
		row.State, row.Problem = uncertain, "operation-fenced"
	}
	return b.saveConnection(raw, row, "scan-complete")
}

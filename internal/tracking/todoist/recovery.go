package todoist

import (
	"context"
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

type recoveryRequest struct {
	Operation string
	Remote    ResourceID
}

func (b *Backend) MapCreation(owner project.ID, generation, operationID string, remote ResourceID) error {
	if !uuid.MatchString(operationID) || !remote.valid() || !uuid.MatchString(generation) {
		return tracking.ErrInvalid
	}
	row, raw, err := b.readConnection(owner)
	if err != nil {
		return err
	}
	if row.Generation != generation || row.Mapping != nil {
		return tracking.ErrConflict
	}
	op, _, err := readRow[operation](b.db, row.journalNamespace(), operationID)
	if err != nil {
		return err
	}
	if !row.recoverableCreation(op) || !row.Ready && op.Section == "" {
		return tracking.ErrConflict
	}
	row.Mapping = &recoveryRequest{Operation: operationID, Remote: remote}
	if row.Problem != "rate-limit" || !row.NextAt.After(b.now()) {
		row.NextAt = time.Time{}
	}
	return b.saveConnection(raw, row, "creation-mapping-requested")
}

func (row connection) recoverableCreation(op operation) bool {
	return op.State == uncertain && op.Mapped == "" && !op.FirstAttempt.IsZero() &&
		len(op.Entries) == 1 && op.Entries[0].Kind != "" &&
		op.Account == row.Account && op.Origin == row.Origin && op.RemoteProject == row.RemoteProject
}

func (b *Backend) mapCreation(ctx context.Context, c *Client, row connection, head []byte) error {
	request := row.Mapping
	op, raw, err := readRow[operation](b.db, row.journalNamespace(), request.Operation)
	if err != nil {
		return err
	}
	if !row.recoverableCreation(op) {
		return b.mappingFailed(row, head)
	}
	if op.Section != "" {
		section, err := c.GetSection(ctx, request.Remote)
		if err != nil {
			return err
		}
		if section.ProjectID != row.RemoteProject || section.Archived || section.Deleted ||
			section.Name != PhaseSectionName(op.Section) || !row.bindSection(op.Section, request.Remote) {
			return b.mappingFailed(row, head)
		}
		op.State, op.Mapped = "observed", request.Remote
		row.Invalid = true
		write := tracking.TodoistReplicaChange{Changes: []store.Change{
			{Namespace: row.sectionAttempts(), Key: string(op.Section), Delete: true},
		}}
		return b.commitRecovery(row, head, op, raw, write)
	}
	if op.Comment == "" {
		task, err := c.GetTask(ctx, request.Remote)
		if err != nil {
			return err
		}
		if task.ProjectID != row.RemoteProject || task.Deleted {
			return b.mappingFailed(row, head)
		}
	} else {
		task, err := b.currentNoteOwner(ctx, c, row, op.Task)
		if err != nil {
			return err
		}
		if task.ProjectID != row.RemoteProject || task.Deleted {
			return b.mappingFailed(row, head)
		}
		notes, err := c.ListComments(ctx, CommentScope{TaskID: task.ID})
		if err != nil {
			return err
		}
		found := false
		for _, note := range notes {
			if note.ID == request.Remote && !note.Deleted {
				found = true
				break
			}
		}
		if !found {
			return b.mappingFailed(row, head)
		}
	}
	write := tracking.TodoistReplicaChange{}
	bound, err := b.creationReceipt(row, op, request.Remote, &write)
	if err != nil {
		return err
	}
	if !bound {
		return b.mappingFailed(row, head)
	}
	op.State, op.Mapped = "observed", request.Remote
	return b.commitRecovery(row, head, op, raw, write)
}

func (b *Backend) mappingFailed(row connection, head []byte) error {
	row.Mapping, row.State, row.Problem = nil, uncertain, "mapping-conflict"
	row.NextAt = b.now().UTC().Add(pollInterval)
	return b.saveConnection(head, row, "creation-mapping-conflict")
}

func (b *Backend) commitRecovery(row connection, head []byte, op operation, raw []byte, write tracking.TodoistReplicaChange) error {
	journal := write.Put(row.journalNamespace(), op.ID, op)
	if row.Active == op.ID {
		row.Active = ""
	}
	if row.Blocked == op.ID {
		row.Blocked = ""
	}
	row.Mapping, row.Problem, row.State, row.Reading, row.NextAt = nil, "", pending, true, time.Time{}
	// Read a new active snapshot to reconsider quarantined resources that may
	// have been blocked by the unknown identity. Prior cursor evidence remains
	// in its staged record/event history. Absence remains no lifecycle proof.
	row.Token = ""
	write.Put(connectionRecords, string(row.Project), row)
	write.Conditions = append(write.Conditions, connectionCheck(row.Project, head),
		store.Condition{Namespace: journal.Namespace, Key: journal.Key, Expected: raw})
	write.Changes = append(write.Changes, store.Change{Namespace: row.unresolvedNamespace(), Key: op.ID, Delete: true})
	if err := b.retireIssue(row, "notice."+providerKey(op.Generation, ResourceID(op.ID)), &write); err != nil {
		return err
	}
	return b.commit(row, "operation-observed", write)
}

func (b *Backend) observeFencedOperation(ctx context.Context, c *Client, row connection, head []byte) (bool, error) {
	op, raw, err := readRow[operation](b.db, row.journalNamespace(), row.Blocked)
	if err != nil {
		return false, err
	}
	if raw == nil || !row.sameOrigin(op) {
		return false, store.ErrCorrupt
	}
	if op.Before == nil {
		return false, nil
	}
	remote, _, err := c.currentTask(ctx, op.Before.Task)
	if err != nil {
		var status *HTTPError
		if errors.As(err, &status) && status.Status == 404 {
			return false, nil
		}
		return false, err
	}
	if !compareDraft(draftOf(remote), op.Baseline) || remotePosition(remote) != op.Position {
		return false, nil
	}
	// A matching read shows current state. It provides no command UUID receipt.
	op.State = "observed"
	return true, b.commitRecovery(row, head, op, raw, tracking.TodoistReplicaChange{})
}

// currentNoteOwner confirms the exact task and its current project before
// publishing a local comment or recording an explicit comment mapping.
func (b *Backend) currentNoteOwner(ctx context.Context, c *Client, row connection, local tracking.TaskID) (Task, error) {
	binding, _, err := b.taskByLocal(row, local)
	if err != nil {
		return Task{}, err
	}
	if binding.Remote == "" {
		return Task{}, store.ErrCorrupt
	}
	return c.GetTask(ctx, binding.Remote)
}

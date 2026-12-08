package todoist

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func (row connection) deferredNamespace(owner ResourceID) string {
	return row.bindingNamespace("deferred") + "." + providerKey(row.Generation, owner)
}

func (row connection) deferredTaskIndex() string {
	return row.bindingNamespace("deferred-task") + "." + row.Generation
}

func (b *Backend) supersedeDeferredTask(row connection, id ResourceID, observed jsontext.Value, write *tracking.TodoistReplicaChange) error {
	key := providerKey("", id)
	index := row.deferredTaskIndex()
	owner, indexed, err := readRow[ResourceID](b.db, index, key)
	if err != nil || indexed == nil {
		return err
	}
	ns := row.deferredNamespace(owner)
	entry, raw, err := readRow[deferredChange](b.db, ns, "task."+key)
	if err != nil {
		return err
	}
	if raw == nil {
		return store.ErrCorrupt
	}
	if bytes.Equal(entry.Change.Wire, observed) {
		return nil
	}
	if err := b.retireIssue(row, entry.Issue, write); err != nil {
		return err
	}
	write.Conditions = append(write.Conditions,
		store.Condition{Namespace: index, Key: key, Expected: indexed},
		store.Condition{Namespace: ns, Key: "task." + key, Expected: raw})
	write.Changes = append(write.Changes,
		store.Change{Namespace: index, Key: key, Delete: true},
		store.Change{Namespace: ns, Key: "task." + key, Delete: true})
	return nil
}

type deferredChange struct {
	Change changeRow
	Issue  string
}

func (b *Backend) deferChange(row connection, owner, id ResourceID, record changeRow, reason string,
	write *tracking.TodoistReplicaChange) error {
	entry := deferredChange{Change: record}
	if reason != "" {
		entry.Issue = quarantineID(row, record)
		if err := b.quarantine(row, record, reason, write); err != nil {
			return err
		}
	}
	key := providerKey("", id)
	if record.Kind == "task" {
		write.Put(row.deferredTaskIndex(), key, owner)
		key = "task." + key
	}
	write.Put(row.deferredNamespace(owner), key, entry)
	return nil
}

func (b *Backend) reconcileDeferred(ctx context.Context, client *Client, row connection, raw []byte, owner taskBinding) (bool, error) {
	ns := row.deferredNamespace(owner.Remote)
	var items, unresolved []store.Record
	err := b.db.ReadRecords(func(view store.RecordView) error {
		var scanErr, identityErr error
		items, scanErr = view.Scan(ns, "", 1)
		unresolved, identityErr = view.Scan(row.unresolvedNamespace(), "", 1)
		return errors.Join(scanErr, identityErr)
	})
	if err != nil || len(items) == 0 || len(unresolved) != 0 {
		return false, err
	}
	var entry deferredChange
	if json.Unmarshal(items[0].Value, &entry, json.RejectUnknownMembers(true)) != nil {
		return false, store.ErrCorrupt
	}
	record := entry.Change
	if record.Kind == "note-owner" {
		updated, err := scopedNote(ctx, client, owner.Remote, record.Wire)
		if err != nil {
			return false, err
		}
		record = updated
	}
	var write tracking.TodoistReplicaChange
	if record.Kind == "note-owner" {
		// An unavailable note does not establish deletion. Preserve its
		// observed reference without preventing later notes from progressing.
		if err := b.quarantine(row, record, "verified comment owner, but comment unavailable", &write); err != nil {
			return false, err
		}
	} else {
		write, err = b.processRemote(row, record)
		if err != nil {
			return false, err
		}
	}
	if entry.Issue != "" {
		if err := b.retireIssue(row, entry.Issue, &write); err != nil {
			return false, err
		}
	}
	if record.Kind == "task" {
		write.Changes = append(write.Changes, store.Change{
			Namespace: row.deferredTaskIndex(), Key: strings.TrimPrefix(items[0].Key, "task."), Delete: true,
		})
	}
	write.Conditions = append(write.Conditions, connectionCheck(row.Project, raw), store.Condition{
		Namespace: ns, Key: items[0].Key, Expected: items[0].Value,
	})
	write.Changes = append(write.Changes, store.Change{Namespace: ns, Key: items[0].Key, Delete: true})
	return true, b.commit(row, "deferred-change-applied", write)
}

func scopedNote(ctx context.Context, client *Client, owner ResourceID, reference jsontext.Value) (changeRow, error) {
	id, err := identity(reference)
	if err != nil || id.Item != owner {
		return changeRow{}, ErrProtocol
	}
	notes, err := client.ListComments(ctx, CommentScope{TaskID: owner})
	if err != nil {
		return changeRow{}, err
	}
	for _, note := range notes {
		if note.ID != id.ID {
			continue
		}
		wire, err := json.Marshal(struct {
			Comment
			Item ResourceID `json:"item_id"`
		}{note, owner})
		return changeRow{"note", wire}, err
	}
	return changeRow{"note-owner", reference}, nil
}

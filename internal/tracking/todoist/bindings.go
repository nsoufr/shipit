package todoist

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

type placementState struct {
	Project       ResourceID
	Parent        ResourceID
	Section       ResourceID
	Status        tracking.Status
	ManagedParent string
	Completed     bool
	Deleted       bool
	Gap           string
}

type taskBinding struct {
	Managed  bool
	Local    tracking.TaskID
	Remote   ResourceID
	First    jsontext.Value `json:",omitempty"`
	Latest   jsontext.Value `json:",omitempty"`
	Base     tracking.TaskDraft
	Position placementState
	Prewrite *placementState
}

type noteBinding struct {
	Local      tracking.CommentID
	LocalTask  tracking.TaskID
	Remote     ResourceID
	RemoteTask ResourceID
	Body       string
	Original   jsontext.Value `json:",omitempty"`
	Latest     jsontext.Value `json:",omitempty"`
}

func (row connection) bindingNamespace(kind string) string {
	return "todoist." + kind + "." + providerKey(row.Origin, row.RemoteProject)
}

func (row connection) identityNamespace(kind string) string {
	return row.bindingNamespace(kind) + ".identity"
}

func (b *Backend) taskByRemote(row connection, id ResourceID) (taskBinding, []byte, error) {
	return b.taskByIdentity(row, providerKey("", id))
}

func (b *Backend) taskByIdentity(row connection, key string) (taskBinding, []byte, error) {
	binding, raw, err := readRow[taskBinding](b.db, row.identityNamespace("task"), key)
	if err != nil || raw == nil {
		return binding, raw, err
	}
	return binding, raw, nil
}

func (b *Backend) taskByLocal(row connection, id tracking.TaskID) (taskBinding, []byte, error) {
	remote, _, err := readRow[ResourceID](b.db, row.bindingNamespace("task"), string(id))
	if err != nil || remote == "" {
		return taskBinding{}, nil, err
	}
	binding, raw, err := b.taskByRemote(row, remote)
	if err == nil && (binding.Local != id || binding.Remote != remote) {
		err = store.ErrCorrupt
	}
	return binding, raw, err
}

func (b *Backend) bindIdentity(row connection, kind, localID string, remote ResourceID, record any, before []byte, write *tracking.TodoistReplicaChange) error {
	ns, ids := row.bindingNamespace(kind), row.identityNamespace(kind)
	forward, forwardRaw, err := readRow[ResourceID](b.db, ns, localID)
	if err != nil {
		return err
	}
	if (before == nil && forwardRaw != nil) || (before != nil && forward != remote) {
		return tracking.ErrConflict
	}
	key := providerKey("", remote)

	write.Conditions = append(write.Conditions, store.Condition{Namespace: ids, Key: key, Expected: before},
		store.Condition{Namespace: ns, Key: localID, Expected: forwardRaw})
	write.Put(ids, key, record)
	if before == nil {
		write.Put(ns, localID, remote)
	}
	return nil
}

func (b *Backend) creationReceipt(row connection, op operation, remote ResourceID, write *tracking.TodoistReplicaChange) (bool, error) {
	kind := "task"
	localID := string(op.Task)
	var rowData any = taskBinding{Managed: true, Local: op.Task, Remote: remote, Base: op.Baseline, Position: op.Position}
	if op.Comment != "" {
		owner, _, err := b.taskByLocal(row, op.Task)
		if err != nil || owner.Remote == "" {
			return false, err
		}
		kind, localID = "note", string(op.Comment)
		rowData = noteBinding{Local: op.Comment, LocalTask: op.Task, Remote: remote, RemoteTask: owner.Remote, Body: op.Body}
	}
	existing, err := b.db.Get(row.identityNamespace(kind), providerKey("", remote))
	if err != nil || existing != nil {
		return false, err
	}
	err = b.bindIdentity(row, kind, localID, remote, rowData, nil, write)
	if errors.Is(err, tracking.ErrConflict) {
		return false, nil
	}
	return err == nil, err
}

func (b *Backend) commit(row connection, kind string, write tracking.TodoistReplicaChange) error {
	if write.Err != nil {
		return write.Err
	}
	event, err := json.Marshal(struct {
		Project    string
		Generation string
		Kind       string
		At         time.Time
	}{string(row.Project), row.Generation, kind, b.now().UTC()})
	if err != nil {
		return err
	}
	write.Events = append(write.Events, store.NewEvent{Namespace: syncEvents, Data: event})
	if row.flowCheck.Namespace != "" {
		write.Conditions = append(write.Conditions, row.flowCheck)
	}
	err = b.db.WriteIf(write.Conditions, write.Changes, write.Events)
	if errors.Is(err, store.ErrConflict) {
		return tracking.ErrConflict
	}
	return err
}

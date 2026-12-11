package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const watcherNoticeNamespace = "execution.watcher_notices"

// EnsureWatcherFailure coalesces retries while an episode is unresolved.
// A new notice keeps its own log reference after the episode is resolved.
func (l *Local) EnsureWatcherFailure(owner project.ID, task TaskID, directory, message, logName string) (bool, error) {
	key := filepath.Join(directory, "latest.log")
	digest := sha256.Sum256([]byte("shipit.phase-watcher:" + directory))
	legacyID := InboxID(hex.EncodeToString(digest[:16]))
	created := false
	err := l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if _, _, err := readTask(db, owner, task); err != nil {
			return nil, nil, err
		}
		raw, err := db.Get(watcherNoticeNamespace, key)
		if err != nil {
			return nil, nil, err
		}
		id := legacyID
		if raw != nil {
			id = InboxID(raw)
			if !id.Valid() {
				return nil, nil, store.ErrCorrupt
			}
		}
		previous, _, err := read(db, inboxNamespace(owner), string(id), decodeInboxEntry)
		switch {
		case err == nil:
			if previous.TaskID != task || previous.Provenance.Author != "shipit-watcher" {
				return nil, nil, store.ErrCorrupt
			}
			if previous.Resolution == nil {
				return nil, nil, nil
			}
		case !errors.Is(err, ErrNotFound) || raw != nil:
			return nil, nil, err
		}
		id = InboxID(newID())
		at := l.now().UTC()
		entry := InboxEntry{ID: id, ProjectID: owner, Revision: 1, CreatedAt: at, UpdatedAt: at,
			InboxDraft: InboxDraft{Kind: InboxIntegrationFailure, TaskID: task, Message: message,
				Provenance: Provenance{Source: SourceUnknown, Author: "shipit-watcher", Reference: filepath.Join(directory, logName)},
				ActionHint: "Review the watcher log in the Shipit data directory."}}
		change, event, err := inboxWrite(entry, "inbox.created")
		created = err == nil
		return []store.Change{change, {Namespace: watcherNoticeNamespace, Key: key, Value: []byte(id)}}, []store.NewEvent{event}, err
	})
	return created && err == nil, err
}

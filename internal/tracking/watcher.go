package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"

	"github.com/contribyard/shipit/internal/project"
)

// EnsureWatcherFailure keeps the first notice for a card and watcher slot,
// preserving its read and resolution receipts across retries and restarts.
func (l *Local) EnsureWatcherFailure(owner project.ID, task TaskID, directory, message string) error {
	digest := sha256.Sum256([]byte("shipit.phase-watcher:" + directory))
	id := InboxID(hex.EncodeToString(digest[:16]))
	_, err := l.createInboxEntry(owner, id, InboxDraft{
		Kind: InboxIntegrationFailure, TaskID: task, Message: message,
		Provenance: Provenance{Source: SourceUnknown, Author: "shipit-watcher", Reference: filepath.Join(directory, "latest.log")},
		ActionHint: "Review the watcher log in the Shipit data directory.",
	})
	if errors.Is(err, ErrConflict) {
		_, err = l.GetInboxEntry(owner, id)
	}
	return err
}

package tracking

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// EnsureWorktreeSkillMismatch records one installation episode per run,
// including cardless runs. Resolving the notice does not reopen the episode.
func (l *Local) EnsureWorktreeSkillMismatch(owner project.ID, run RunID, logName string) (bool, error) {
	hash := sha256.Sum256([]byte("shipit.worktree-skill-mismatch:" + string(run)))
	id := InboxID(hex.EncodeToString(hash[:16]))
	at := l.now().UTC()
	created := false
	err := l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if _, _, err := readProject(db, owner); err != nil {
			return nil, nil, err
		}
		if existing, err := db.Get(inboxNamespace(owner), string(id)); existing != nil || err != nil {
			return nil, nil, err
		}
		entry := InboxEntry{ID: id, ProjectID: owner, Revision: 1, CreatedAt: at, UpdatedAt: at,
			InboxDraft: InboxDraft{Kind: InboxIntegrationFailure,
				Message:    "Worktree skill installation was skipped because the checkout does not match the accepted skill trees.",
				ActionHint: "Read the run log and commit the reviewed skills and their companion files before retrying.",
				Provenance: Provenance{Source: SourceUnknown, Author: "shipit-worktree-skills", Reference: logName}}}
		change, event, err := inboxWrite(entry, "inbox.created")
		created = err == nil
		return []store.Change{change}, []store.NewEvent{event}, err
	})
	return created && err == nil, err
}

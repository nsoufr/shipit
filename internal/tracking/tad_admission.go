package tracking

import (
	json "encoding/json/v2"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func tadAttempts(owner project.ID) string { return "tad.attempts." + string(owner) }

func readTADAttempt(db recordGetter, owner project.ID, id RunID) (TADAttempt, error) {
	attempt, _, err := read(db, tadAttempts(owner), string(id), func(_, key string, raw []byte) (TADAttempt, error) {
		var attempt TADAttempt
		if json.Unmarshal(raw, &attempt, inboxDecodeOptions) != nil ||
			!attempt.valid() || string(attempt.RunID) != key || attempt.Repository.ProjectID != owner {
			return TADAttempt{}, store.ErrCorrupt
		}
		return attempt, nil
	})
	return attempt, err
}

package tracking

import (
	"bytes"
	"context"
	"time"

	json "encoding/json/v2"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// cardPinEvents is the audit namespace of pin changes. Metrics and the
// workflow read only the tracking audit namespace, so a pin never counts as
// workflow activity; its project_id wakes only that project's overviews.
const cardPinEvents = "tracking.card_pins"

// cardPinned is the whole value of a pin record. Unpinning deletes it.
var cardPinned = []byte("1")

func cardPinNamespace(owner project.ID) string {
	return cardPinEvents + "." + string(owner)
}

// CardPin is the operator's pin of one task's board cards. A pin is a board
// preference: it is not part of the task, its revision or its Todoist
// projection, and it grants or records no workflow decision.
type CardPin struct {
	ProjectID project.ID `json:"project_id"`
	TaskID    TaskID     `json:"task_id"`
	Pinned    bool       `json:"pinned"`
}

func readCardPin(db recordGetter, owner project.ID, id TaskID) (bool, error) {
	raw, err := db.Get(cardPinNamespace(owner), string(id))
	if err != nil || raw == nil {
		return false, err
	}
	if !bytes.Equal(raw, cardPinned) {
		return false, store.ErrCorrupt
	}
	return true, nil
}

// SetCardPin pins or unpins the cards of an existing task. Setting the
// current state again writes nothing, so a retried request is safe.
func (l *Local) SetCardPin(ctx context.Context, owner project.ID, id TaskID, pinned bool) (CardPin, error) {
	result := CardPin{ProjectID: owner, TaskID: id, Pinned: pinned}
	err := l.db.WriteFromViewContext(ctx, func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if _, _, err := readTask(db, owner, id); err != nil {
			return nil, nil, err
		}
		current, err := readCardPin(db, owner, id)
		if err != nil || current == pinned {
			return nil, nil, err
		}
		event, _ := json.Marshal(struct {
			CardPin
			At time.Time `json:"at"`
		}{result, l.now().UTC()})
		return []store.Change{{Namespace: cardPinNamespace(owner), Key: string(id), Value: cardPinned, Delete: !pinned}},
			[]store.NewEvent{{Namespace: cardPinEvents, Data: event}}, nil
	})
	if err != nil {
		return CardPin{}, err
	}
	return result, nil
}

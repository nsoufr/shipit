package tracking

import (
	"context"
	"fmt"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const flowReadabilityNamespace = "project.flow.readability"

const flowReadNoticeThreshold = 3

// ObserveFlowReadability persists one saturating counter per project. A
// nonempty path records an unreadable file. An empty path ends the episode.
func (l *Local) ObserveFlowReadability(ctx context.Context, owner project.ID, unreadable string) error {
	key := string(owner)
	readCount := func(db recordGetter) (int, error) {
		raw, err := db.Get(flowReadabilityNamespace, key)
		if err != nil || raw == nil {
			return 0, err
		}
		if len(raw) != 1 || raw[0] < '1' || raw[0] > '0'+flowReadNoticeThreshold {
			return 0, store.ErrCorrupt
		}
		return int(raw[0] - '0'), nil
	}
	unchanged := func(count int) bool {
		if unreadable == "" {
			return count == 0
		}
		return count == flowReadNoticeThreshold
	}
	count, err := readCount(l.db)
	if err != nil || unchanged(count) {
		return err
	}
	return l.db.WriteFromViewContext(ctx, func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		count, err := readCount(db)
		if err != nil || unchanged(count) {
			return nil, nil, err
		}
		if unreadable == "" {
			count = 0
		} else {
			count++
		}
		_, event := deliveryWrite(flowReadabilityNamespace, key, struct {
			ProjectID project.ID `json:"project_id"`
			Count     int        `json:"count"`
		}{owner, count})
		changes := []store.Change{{Namespace: flowReadabilityNamespace, Key: key, Value: []byte{byte('0' + count)}, Delete: count == 0}}
		events := []store.NewEvent{event}
		if count == flowReadNoticeThreshold {
			at := l.now().UTC()
			entry := InboxEntry{ID: InboxID(newID()), ProjectID: owner, Revision: 1, CreatedAt: at, UpdatedAt: at,
				InboxDraft: InboxDraft{
					Kind:       InboxIntegrationFailure,
					Message:    fmt.Sprintf("Repository flow file cannot be read: %q.", unreadable),
					ActionHint: "Check repository file permissions and storage.",
					Provenance: Provenance{Source: SourceUnknown, Author: "shipit-flow"},
				}}
			change, event, err := inboxWrite(entry, "inbox.created")
			if err != nil {
				return nil, nil, err
			}
			changes, events = append(changes, change), append(events, event)
		}
		return changes, events, nil
	})
}

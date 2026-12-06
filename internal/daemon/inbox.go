package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// Temporary signatures for the Task 12b red validation.
func (c Client) CreateInboxEntry(context.Context, project.ID, tracking.InboxDraft) (tracking.InboxEntry, error) {
	return tracking.InboxEntry{}, ErrUnknownMethod
}

func (c Client) GetInboxEntry(context.Context, project.ID, tracking.InboxID) (tracking.InboxEntry, error) {
	return tracking.InboxEntry{}, ErrUnknownMethod
}

func (c Client) ListInboxEntries(context.Context, project.ID, tracking.InboxFilter, tracking.PageRequest) (tracking.Page[tracking.InboxEntry], error) {
	return tracking.Page[tracking.InboxEntry]{}, ErrUnknownMethod
}

func (c Client) AcknowledgeInboxEntry(context.Context, project.ID, tracking.InboxID, uint64, string) (tracking.InboxEntry, error) {
	return tracking.InboxEntry{}, ErrUnknownMethod
}

func (c Client) ResolveInboxEntry(context.Context, project.ID, tracking.InboxID, uint64, tracking.InboxResolutionInput) (tracking.InboxEntry, error) {
	return tracking.InboxEntry{}, ErrUnknownMethod
}

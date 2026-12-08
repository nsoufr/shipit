package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/tracking"
)

const overviewMethod = "overview.snapshot"

func (c Client) Overview(ctx context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
	if !q.Valid() {
		return tracking.OverviewSnapshot{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, overviewMethod, q, func(s tracking.OverviewSnapshot) bool {
		return s.Matches(q)
	}, false)
}

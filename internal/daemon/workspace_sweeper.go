package daemon

import (
	"context"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

const workspaceReleaseBudget = 30 * time.Second

// sweepWorkspaces releases the owned resources of finished runs whose inline
// release did not complete, for example after a daemon restart or a release
// that failed within its budget. Release repeats every ownership check, so a
// dirty or interrupted workspace stays retained and is seen again next pass.
func sweepWorkspaces(ctx context.Context, m *Resources, limit int) {
	for cursor := ""; ; {
		page, err := m.local.ListProjects(tracking.PageRequest{Cursor: cursor, Limit: limit})
		if err != nil {
			return
		}
		for _, owner := range page.Items {
			ids, _ := m.local.ReleasableRunResources(owner.ID)
			for _, id := range ids {
				if ctx.Err() != nil {
					return
				}
				release, cancel := context.WithTimeout(ctx, workspaceReleaseBudget)
				_, _ = m.Release(release, owner.ID, id)
				cancel()
			}
		}
		if page.NextCursor == "" {
			return
		}
		cursor = page.NextCursor
	}
}

// Release finished workspaces even when the board and CLI are closed.
func loopWorkspaces(ctx context.Context, m *Resources, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			sweepWorkspaces(ctx, m, tracking.MaxPageSize)
		}
	}
}

package daemon

import (
	"context"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const probeHistory = "project.probe.show"

type probeHistoryParams struct {
	projectScope
	ID tracking.RunID `json:"id,omitempty"`
}

// GetProbeHistory reads a retained deployment-probe run. An empty ID reads
// the latest run for the project.
func (c Client) GetProbeHistory(ctx context.Context, owner project.ID, id tracking.RunID) (tracking.ProbeView, error) {
	p := probeHistoryParams{projectScope{owner}, id}
	if !owner.Valid() || id != "" && !id.Valid() {
		return tracking.ProbeView{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, probeHistory, p, func(view tracking.ProbeView) bool {
		return view.ProjectID == owner && (id == "" || view.ID == id) && view.ProbeRun.Valid()
	}, false)
}

package daemon

import (
	"context"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

const metricsQueryMethod = "metrics.query"

func dispatchMetrics(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return track(ctx, req.Params, func(q tracking.MetricsQuery) (tracking.MetricsReport, error) {
		return local.QueryMetrics(ctx, q)
	})
}

// QueryMetrics reads the durable workflow and production evidence through the
// daemon, independent of the tracking transport.
func (c Client) QueryMetrics(ctx context.Context, q tracking.MetricsQuery) (tracking.MetricsReport, error) {
	if !q.Valid() {
		return tracking.MetricsReport{}, tracking.ErrInvalid
	}
	q.From, q.To = q.From.UTC(), q.To.UTC()
	return callTracking(ctx, c, metricsQueryMethod, q, func(r tracking.MetricsReport) bool {
		return r.ProjectID == q.ProjectID && r.From == q.From && r.To == q.To && r.AsOf.Location() == time.UTC &&
			!r.AsOf.Before(r.To) && r.EvidenceWatermark <= r.SourceWatermark &&
			r.CaughtUp == (r.EvidenceWatermark == r.SourceWatermark) && r.CaughtUp == (r.MetricsValues != nil)
	}, false)
}

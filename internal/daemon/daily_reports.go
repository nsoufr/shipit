package daemon

import (
	"context"
	"log"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	dailyQuery          = "report.daily"
	dailyPublished      = "report.daily.published"
	dailyScheduleGet    = "report.daily.schedule.get"
	dailyScheduleChange = "report.daily.schedule.change"
)

func dispatchDailyReport(ctx context.Context, local *tracking.Local, file string, req request) (any, errorCode) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	switch req.Method {
	case dailyQuery:
		return track(ctx, req.Params, func(q tracking.DailyReportQuery) (tracking.DailyReport, error) {
			return local.QueryDailyReport(ctx, q, reportFlow(file, q.ProjectID))
		})
	case dailyPublished:
		return track(ctx, req.Params, func(p inboxScope) (tracking.PublishedDailyReport, error) {
			return local.GetPublishedDailyReport(p.ProjectID, p.EntryID)
		})
	case dailyScheduleGet:
		return track(ctx, req.Params, func(p projectScope) (tracking.DailySchedule, error) {
			return local.GetDailySchedule(p.ProjectID)
		})
	default: // dailyScheduleChange
		return track(ctx, req.Params, func(p tracking.DailyScheduleChange) (tracking.DailySchedule, error) {
			return local.ChangeDailySchedule(ctx, p)
		})
	}
}

func (c Client) QueryDailyReport(ctx context.Context, query tracking.DailyReportQuery) (tracking.DailyReport, error) {
	if !query.ProjectID.Valid() {
		return tracking.DailyReport{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, dailyQuery, query, func(r tracking.DailyReport) bool {
		return r.ProjectID == query.ProjectID && r.Valid() &&
			(query.Date == "" || query.Date == r.Date) && (query.Timezone == "" || query.Timezone == r.Timezone)
	}, false)
}

func (c Client) GetPublishedDailyReport(ctx context.Context, owner project.ID, id tracking.InboxID) (tracking.PublishedDailyReport, error) {
	p := inboxScope{projectScope{owner}, id}
	if !p.valid() {
		return tracking.PublishedDailyReport{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, dailyPublished, p, func(r tracking.PublishedDailyReport) bool {
		return r.ProjectID == owner && r.InboxID == id && r.Valid()
	}, false)
}

func (c Client) GetDailySchedule(ctx context.Context, owner project.ID) (tracking.DailySchedule, error) {
	if !owner.Valid() {
		return tracking.DailySchedule{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, dailyScheduleGet, projectScope{owner}, func(s tracking.DailySchedule) bool {
		return s.ProjectID == owner && s.Valid()
	}, false)
}

func (c Client) ChangeDailySchedule(ctx context.Context, change tracking.DailyScheduleChange) (tracking.DailySchedule, error) {
	if !change.Valid() {
		return tracking.DailySchedule{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, dailyScheduleChange, change, func(s tracking.DailySchedule) bool {
		if s.ProjectID != change.ProjectID || s.Version == 0 || !s.Valid() {
			return false
		}
		if change.Action == tracking.DailyScheduleSet {
			return s.Timezone == change.Timezone && s.LocalTime == change.LocalTime
		}
		return s.Enabled == (change.Action == tracking.DailyScheduleEnable)
	}, true)
}

func loopDailyReports(ctx context.Context, local *tracking.Local, interval time.Duration, file string) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var cursor project.ID
	configured := func(owner project.ID) flow.Definition { return reportFlow(file, owner) }
	for ctx.Err() == nil {
		next, err := local.TickDailyReports(ctx, cursor, configured)
		cursor = next
		if err != nil && ctx.Err() == nil {
			log.Printf("shipit: daily report publication pending: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

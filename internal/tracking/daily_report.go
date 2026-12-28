package tracking

import (
	"context"
	json "encoding/json/v2"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

type DailyReportQuery struct {
	ProjectID project.ID `json:"project_id"`
	Date      string     `json:"date,omitempty"`
	Timezone  string     `json:"timezone,omitempty"`
}

type DailyReport struct {
	ProjectID   project.ID     `json:"project_id"`
	Date        string         `json:"date"`
	Timezone    string         `json:"timezone"`
	DayStart    time.Time      `json:"day_start"`
	DayEnd      time.Time      `json:"day_end"`
	CompleteDay bool           `json:"complete_day"`
	Metrics     *MetricsReport `json:"metrics,omitempty"`
}

type PublishedDailyReport struct {
	DailyReport
	InboxID         InboxID   `json:"inbox_id"`
	ScheduleVersion uint64    `json:"schedule_version"`
	LocalTime       string    `json:"local_time"`
	ScheduledAt     time.Time `json:"scheduled_at"`
	PublishedAt     time.Time `json:"published_at"`
}

func validReportTime(at time.Time) bool { return validInboxTime(at) && at.Year() <= 9999 }

// Valid checks the snapshot shape without reinterpreting its recorded UTC
// interval using the host's present timezone rules.
func (r DailyReport) Valid() bool {
	_, dateErr := parseReportDate(r.Date)
	if !r.ProjectID.Valid() || dateErr != nil || !reportZoneName(r.Timezone) ||
		!validReportTime(r.DayStart) || !validReportTime(r.DayEnd) || !r.DayStart.Before(r.DayEnd) {
		return false
	}
	if r.Metrics == nil {
		return !r.CompleteDay
	}
	m := r.Metrics
	return m.MetricsQuery.Valid() && m.ProjectID == r.ProjectID && m.From == r.DayStart &&
		m.To.Location() == time.UTC && !m.To.After(r.DayEnd) && r.CompleteDay == m.To.Equal(r.DayEnd) &&
		validReportTime(m.AsOf) && !m.AsOf.Before(m.To) && m.EvidenceWatermark <= m.SourceWatermark &&
		m.CaughtUp == (m.EvidenceWatermark == m.SourceWatermark) && m.CaughtUp == (m.MetricsValues != nil)
}

func (r PublishedDailyReport) Valid() bool {
	_, clockErr := parseReportTime(r.LocalTime)
	return r.DailyReport.Valid() && r.CompleteDay && r.Metrics.CaughtUp && r.InboxID.Valid() &&
		r.ScheduleVersion != 0 && clockErr == nil && validReportTime(r.ScheduledAt) && validReportTime(r.PublishedAt) &&
		!r.ScheduledAt.Before(r.DayEnd) && !r.Metrics.AsOf.Before(r.ScheduledAt) && !r.PublishedAt.Before(r.Metrics.AsOf)
}

// QueryDailyReport uses the selected local calendar day to bound an ordinary
// metrics request. There is no metrics interval at the exact start of today.
func (l *Local) QueryDailyReport(ctx context.Context, q DailyReportQuery, configured flow.Definition) (DailyReport, error) {
	if q.Timezone == "" {
		schedule, err := l.GetDailySchedule(q.ProjectID)
		if err != nil {
			return DailyReport{}, err
		}
		q.Timezone = schedule.Timezone
	} else if _, err := l.GetProject(q.ProjectID); err != nil {
		return DailyReport{}, err
	}
	loc, err := dailyLocation(q.Timezone)
	if err != nil {
		return DailyReport{}, err
	}
	now := l.now().UTC()
	today := localDate(now, loc)
	var date time.Time
	var day dailyInterval
	if q.Date == "" {
		date, day = previousReportDay(calendarDay(today, 0, loc).from, loc)
	} else {
		date, err = parseReportDate(q.Date)
		if err != nil || date.After(today) {
			return DailyReport{}, ErrInvalid
		}
		day = calendarDay(date, 0, loc)
	}
	if day.split || !validReportTime(day.from) || !validReportTime(day.to) {
		return DailyReport{}, ErrDailyCalendar
	}
	return l.dailyMetrics(ctx, q.ProjectID, q.Timezone, date, day, now, configured)
}

func (l *Local) dailyMetrics(ctx context.Context, owner project.ID, zone string, date time.Time, day dailyInterval, now time.Time, configured flow.Definition) (DailyReport, error) {
	report := DailyReport{
		ProjectID: owner, Date: date.Format(reportDateLayout), Timezone: zone,
		DayStart: day.from, DayEnd: day.to, CompleteDay: !now.Before(day.to),
	}
	end := earlierTime(now, day.to)
	if end.Equal(day.from) {
		return report, ctx.Err()
	}
	metrics, err := l.QueryMetricsWithFlow(ctx, MetricsQuery{ProjectID: owner, From: day.from, To: end}, configured)
	if err != nil {
		return DailyReport{}, err
	}
	report.Metrics = &metrics
	return report, nil
}

func dailyPublicationNamespace(owner project.ID) string {
	return "reports.daily.published." + string(owner)
}

// GetPublishedDailyReport reads the original snapshot without modifying the
// associated inbox item's read or resolution state.
func (l *Local) GetPublishedDailyReport(owner project.ID, id InboxID) (PublishedDailyReport, error) {
	if !owner.Valid() || !id.Valid() {
		return PublishedDailyReport{}, ErrInvalid
	}
	var report PublishedDailyReport
	err := l.db.ReadRecords(func(view store.RecordView) error {
		if _, _, err := readProject(view, owner); err != nil {
			return err
		}
		ns := dailyPublicationNamespace(owner)
		saved, _, err := read(view, ns, string(id), decodeDailyPublication)
		if err != nil {
			return err
		}
		report = saved
		entry, _, err := read(view, inboxNamespace(owner), string(id), decodeInboxEntry)
		if err != nil {
			return inboxReferenceError(err)
		}
		if entry.Kind != InboxNotification || entry.TaskID != "" || entry.CreatedAt != report.PublishedAt ||
			entry.Provenance != dailyReportProvenance(id) {
			return store.ErrCorrupt
		}
		return nil
	})
	if err != nil {
		return PublishedDailyReport{}, err
	}
	return report, nil
}

func decodeDailyPublication(namespace, key string, raw []byte) (PublishedDailyReport, error) {
	var report PublishedDailyReport
	if json.Unmarshal(raw, &report, json.RejectUnknownMembers(true)) != nil || !report.Valid() ||
		dailyPublicationNamespace(report.ProjectID) != namespace || string(report.InboxID) != key ||
		dailyReportID(report.ProjectID, report.Date) != report.InboxID {
		return PublishedDailyReport{}, store.ErrCorrupt
	}
	return report, nil
}

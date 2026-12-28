package tracking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const dailySchedules = "reports.daily.schedules"
const dailyPageSize = 16

type DailySchedule struct {
	ProjectID         project.ID `json:"project_id"`
	Timezone          string     `json:"timezone,omitempty"`
	LocalTime         string     `json:"local_time,omitempty"`
	Enabled           bool       `json:"enabled"`
	Version           uint64     `json:"version"`
	EffectiveAt       time.Time  `json:"effective_at,omitzero"`
	LastPublishedDate string     `json:"last_published_date,omitempty"`
}

func (s DailySchedule) Valid() bool {
	if !s.ProjectID.Valid() {
		return false
	}
	if s.Version == 0 {
		return s == (DailySchedule{ProjectID: s.ProjectID})
	}
	_, clockErr := parseReportTime(s.LocalTime)
	_, dateErr := parseReportDate(s.LastPublishedDate)
	return reportZoneName(s.Timezone) && clockErr == nil && validReportTime(s.EffectiveAt) &&
		(s.LastPublishedDate == "" || dateErr == nil)
}

const (
	DailyScheduleSet     = "set"
	DailyScheduleEnable  = "enable"
	DailyScheduleDisable = "disable"
)

type DailyScheduleChange struct {
	ProjectID project.ID `json:"project_id"`
	Action    string     `json:"action"`
	Timezone  string     `json:"timezone,omitempty"`
	LocalTime string     `json:"local_time,omitempty"`
}

func (p DailyScheduleChange) Valid() bool {
	if !p.ProjectID.Valid() {
		return false
	}
	switch p.Action {
	case DailyScheduleSet:
		_, clockErr := parseReportTime(p.LocalTime)
		_, zoneErr := dailyLocation(p.Timezone)
		return clockErr == nil && zoneErr == nil
	case DailyScheduleEnable, DailyScheduleDisable:
		return p.Timezone == "" && p.LocalTime == ""
	default:
		return false
	}
}

func decodeDailySchedule(owner project.ID, raw []byte) (DailySchedule, error) {
	if raw == nil {
		return DailySchedule{ProjectID: owner}, nil
	}
	var s DailySchedule
	if json.Unmarshal(raw, &s, json.RejectUnknownMembers(true)) != nil || s.ProjectID != owner || s.Version == 0 || !s.Valid() {
		return DailySchedule{}, store.ErrCorrupt
	}
	return s, nil
}

func readDailySchedule(db recordGetter, owner project.ID) (DailySchedule, error) {
	raw, err := db.Get(dailySchedules, string(owner))
	if err != nil {
		return DailySchedule{}, err
	}
	return decodeDailySchedule(owner, raw)
}

func (l *Local) GetDailySchedule(owner project.ID) (DailySchedule, error) {
	if _, err := l.GetProject(owner); err != nil {
		return DailySchedule{}, err
	}
	return readDailySchedule(l.db, owner)
}

// ChangeDailySchedule is an idempotent setter. Only an explicit enable can
// enable a new schedule; setting the time or timezone preserves existing opt-in.
func (l *Local) ChangeDailySchedule(ctx context.Context, p DailyScheduleChange) (DailySchedule, error) {
	if !p.Valid() {
		return DailySchedule{}, ErrInvalid
	}
	var result DailySchedule
	err := l.db.WriteFromViewContext(ctx, func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if _, _, err := readProject(view, p.ProjectID); err != nil {
			return nil, nil, err
		}
		current, err := readDailySchedule(view, p.ProjectID)
		if err != nil {
			return nil, nil, err
		}
		result = current
		if p.Action == DailyScheduleSet {
			result.LocalTime, result.Timezone = p.LocalTime, p.Timezone
		} else {
			if current.Version == 0 {
				return nil, nil, ErrNotFound
			}
			result.Enabled = p.Action == DailyScheduleEnable
		}
		if result == current {
			return nil, nil, nil
		}
		if current.Version == math.MaxUint64 {
			return nil, nil, ErrConflict
		}
		now := l.now().UTC()
		if !validReportTime(now) {
			return nil, nil, ErrInvalid
		}
		result.Version++
		result.EffectiveAt = laterTime(now, current.EffectiveAt)
		change, event := recordWrite(dailySchedules, string(result.ProjectID), result)
		return []store.Change{change}, []store.NewEvent{event}, nil
	})
	if err != nil {
		return DailySchedule{}, err
	}
	return result, nil
}

type dailySlot struct {
	date     time.Time
	interval dailyInterval
	due      time.Time
	expires  time.Time
}

func (s DailySchedule) dueSlot(now time.Time) (dailySlot, error) {
	loc, err := dailyLocation(s.Timezone)
	if err != nil {
		return dailySlot{}, err
	}
	at, _ := parseReportTime(s.LocalTime) // The persisted schedule has been validated.
	date := localDate(now, loc)
	var expires time.Time
	for range 3 {
		day := calendarDay(date, at, loc)
		if !day.due.IsZero() {
			if !now.Before(day.due) {
				if day.due.Before(s.EffectiveAt) {
					break
				}
				reportDate, reportDay := previousReportDay(day.from, loc)
				if reportDate.Format(reportDateLayout) <= s.LastPublishedDate {
					break
				}
				if reportDay.split {
					return dailySlot{}, ErrDailyCalendar
				}
				if expires.IsZero() {
					expires = nextDailyDue(date, at, loc)
				}
				return dailySlot{reportDate, reportDay, day.due, expires}, nil
			}
			expires = day.due
		}
		date = date.AddDate(0, 0, -1)
	}
	return dailySlot{}, nil
}

func nextDailyDue(date time.Time, at time.Duration, loc *time.Location) time.Time {
	tomorrow := calendarDay(date.AddDate(0, 0, 1), at, loc)
	if !tomorrow.due.IsZero() {
		return tomorrow.due
	}
	return calendarDay(date.AddDate(0, 0, 2), at, loc).due
}

// TickDailyReports processes one bounded page and returns an exclusive cursor
// for the next tick. A row failure leaves later rows eligible for processing.
func (l *Local) TickDailyReports(ctx context.Context, after project.ID, configured func(project.ID) flow.Definition) (project.ID, error) {
	rows, err := l.db.Scan(dailySchedules, string(after), dailyPageSize+1)
	if err != nil {
		return "", err
	}
	var next project.ID
	if len(rows) > dailyPageSize {
		rows = rows[:dailyPageSize]
		next = project.ID(rows[dailyPageSize-1].Key)
	}
	var failures error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return after, err
		}
		schedule, err := decodeDailySchedule(project.ID(row.Key), row.Value)
		if err == nil && schedule.Enabled {
			work, cancel := context.WithTimeout(ctx, time.Second)
			err = l.publishDueDailyReport(work, schedule, configured)
			cancel()
		}
		failures = errors.Join(failures, err)
	}
	return next, failures
}

func (l *Local) publishDueDailyReport(ctx context.Context, schedule DailySchedule, configured func(project.ID) flow.Definition) error {
	now := l.now().UTC()
	slot, err := schedule.dueSlot(now)
	if err != nil || slot.due.IsZero() {
		return err
	}
	report, err := l.dailyMetrics(ctx, schedule.ProjectID, schedule.Timezone, slot.date, slot.interval, now, configured(schedule.ProjectID))
	if err != nil || !report.Metrics.CaughtUp {
		return err
	}
	return l.commitDailyPublication(ctx, schedule, slot, report)
}

// The inbox ID identifies the project's immutable reporting date across
// schedule versions. The schedule also remembers the latest published date.
func dailyReportID(owner project.ID, date string) InboxID {
	digest := sha256.Sum256([]byte("shipit:daily-report:" + string(owner) + ":" + date))
	return InboxID(hex.EncodeToString(digest[:16]))
}

func dailyReportProvenance(id InboxID) Provenance {
	return Provenance{Source: SourceUnknown, Author: "Shipit daily reports", Reference: string(id)}
}

func (l *Local) commitDailyPublication(ctx context.Context, calculated DailySchedule, slot dailySlot, report DailyReport) error {
	owner := calculated.ProjectID
	id := dailyReportID(owner, report.Date)
	message := FormatDailyReport(report)
	if len(message) > inboxMessageLimit {
		message = fmt.Sprintf("Daily report for %s (%s) is ready.", report.Date, report.Timezone)
	}
	draft := InboxDraft{
		Kind: InboxNotification, Message: message,
		ActionHint: "Run shipit report daily published --inbox-id " + string(id) + " --project-id " + string(owner) + " to view the original report.",
		Provenance: dailyReportProvenance(id),
	}
	return l.db.WriteFromViewContext(ctx, func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		current, err := readDailySchedule(view, owner)
		if err != nil {
			return nil, nil, err
		}
		at := l.now().UTC()
		if !current.Enabled || current.Version != calculated.Version || report.Date <= current.LastPublishedDate ||
			at.Before(report.Metrics.AsOf) || !slot.expires.IsZero() && !at.Before(slot.expires) {
			return nil, nil, nil
		}
		if _, _, err := readProject(view, owner); err != nil {
			return nil, nil, err
		}
		publication := PublishedDailyReport{
			DailyReport: report, InboxID: id, ScheduleVersion: current.Version,
			LocalTime: current.LocalTime, ScheduledAt: slot.due, PublishedAt: at,
		}
		if !publication.Valid() || !draft.Valid() {
			return nil, nil, ErrInvalid
		}
		for _, namespace := range []string{inboxNamespace(owner), dailyPublicationNamespace(owner)} {
			prior, err := view.Get(namespace, string(id))
			if err != nil || prior != nil {
				return nil, nil, errors.Join(ErrConflict, err)
			}
		}
		raw, snapshotErr := json.Marshal(publication)
		inbox, notice, inboxErr := inboxWrite(InboxEntry{
			ID: id, ProjectID: owner, InboxDraft: draft, Revision: 1, CreatedAt: at, UpdatedAt: at,
		}, "inbox.created")
		if err := errors.Join(snapshotErr, inboxErr); err != nil {
			return nil, nil, err
		}
		current.LastPublishedDate = report.Date
		head, audit := recordWrite(dailySchedules, string(owner), current)
		snapshot := store.Change{Namespace: dailyPublicationNamespace(owner), Key: string(id), Value: raw}
		return []store.Change{head, snapshot, inbox}, []store.NewEvent{audit, notice}, nil
	})
}

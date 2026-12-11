package daemon

import (
	"context"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestDailyReportsClientScopeAndReceiptValidation(t *testing.T) {
	ctx := t.Context()
	client := Client{}
	_, err := client.QueryDailyReport(ctx, tracking.DailyReportQuery{})
	wantError(t, err, tracking.ErrInvalid)
	_, err = client.GetPublishedDailyReport(ctx, projectOne, "")
	wantError(t, err, tracking.ErrInvalid)
	_, err = client.GetDailySchedule(ctx, "")
	wantError(t, err, tracking.ErrInvalid)
	_, err = client.ChangeDailySchedule(ctx, tracking.DailyScheduleChange{ProjectID: projectOne, Action: "bogus"})
	wantError(t, err, tracking.ErrInvalid)

	d := workflowTime
	e := d.AddDate(0, 0, 1)
	query := tracking.DailyReportQuery{ProjectID: projectOne, Date: "2026-01-01", Timezone: "UTC"}
	report := tracking.DailyReport{ProjectID: projectOne, Date: query.Date, Timezone: query.Timezone,
		DayStart: d, DayEnd: e, CompleteDay: true,
		Metrics: &tracking.MetricsReport{MetricsQuery: tracking.MetricsQuery{ProjectID: projectOne, From: d, To: e},
			AsOf: e, CaughtUp: true, MetricsValues: &tracking.MetricsValues{DonePhase: tracking.PhaseShip}},
	}
	workflowReply(t, dailyQuery, report, true, false, func(c Client) (tracking.DailyReport, error) {
		return c.QueryDailyReport(ctx, query)
	})
	for _, changed := range []tracking.DailyReport{
		{Date: query.Date, Timezone: "UTC", ProjectID: projectOne},
		{Date: query.Date, Timezone: "Europe/Paris", ProjectID: projectOne, DayStart: d, DayEnd: e},
	} {
		workflowReply(t, dailyQuery, changed, false, false, func(c Client) (tracking.DailyReport, error) {
			return c.QueryDailyReport(ctx, query)
		})
	}
	id := tracking.InboxID(strings.Repeat("a", 32))
	pub := tracking.PublishedDailyReport{DailyReport: report, InboxID: id, ScheduleVersion: 3,
		LocalTime: "00:00", ScheduledAt: e, PublishedAt: e}
	workflowReply(t, dailyPublished, pub, true, false, func(c Client) (tracking.PublishedDailyReport, error) {
		return c.GetPublishedDailyReport(ctx, projectOne, id)
	})
	pub.PublishedAt = e.Add(-time.Second)
	workflowReply(t, dailyPublished, pub, false, false, func(c Client) (tracking.PublishedDailyReport, error) {
		return c.GetPublishedDailyReport(ctx, projectOne, id)
	})

	s := tracking.DailySchedule{ProjectID: projectOne, Timezone: "UTC", LocalTime: "08:00", Version: 2, EffectiveAt: d}
	p := tracking.DailyScheduleChange{ProjectID: projectOne, Action: tracking.DailyScheduleSet, Timezone: s.Timezone, LocalTime: s.LocalTime}
	workflowReply(t, dailyScheduleChange, s, true, true, func(c Client) (tracking.DailySchedule, error) {
		return c.ChangeDailySchedule(ctx, p)
	})
	p.Action, p.Timezone, p.LocalTime = tracking.DailyScheduleEnable, "", ""
	workflowReply(t, dailyScheduleChange, s, false, true, func(c Client) (tracking.DailySchedule, error) {
		return c.ChangeDailySchedule(ctx, p)
	})
	workflowReply(t, dailyScheduleChange, tracking.DailySchedule{ProjectID: projectOne}, false, true, func(c Client) (tracking.DailySchedule, error) {
		return c.ChangeDailySchedule(ctx, p)
	})
	workflowReply(t, dailyScheduleGet, tracking.DailySchedule{ProjectID: projectOne, Enabled: true}, false, false,
		func(c Client) (tracking.DailySchedule, error) {
			return c.GetDailySchedule(ctx, projectOne)
		})
}

func TestDailyReportLoopContinuesTicksAfterStoreFailure(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "worker.db"))
	check(t, err)
	defer func() { check(t, db.Close()) }()
	local := tracking.NewLocal(db, func() time.Time { return workflowTime })
	owner := project.ID(strings.Repeat("c", 64))
	_, err = local.CreateProject(owner, tracking.ProjectDraft{Name: "Recoverable worker fixture"})
	check(t, err)
	check(t, db.Write([]store.Change{{Namespace: "reports.daily.schedules", Key: string(projectOne), Value: []byte("malformed")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	observedError := make(chan struct{}, 1)
	originalLog := log.Writer()
	log.SetOutput(bodyWriterFunc(func(line []byte) (int, error) {
		if strings.Contains(string(line), "shipit: daily report publication pending: corrupt Shipit database") {
			select {
			case observedError <- struct{}{}:
			default:
			}
		}
		return originalLog.Write(line)
	}))
	defer log.SetOutput(originalLog)
	out, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan struct{})
	go func() {
		loopDailyReports(out, local, time.Millisecond, "")
		close(done)
	}()
	select {
	case <-observedError:
	case <-time.After(time.Second):
		t.Fatal("daily worker did not report the corrupt schedule")
	}
	setup := tracking.NewLocal(db, func() time.Time { return workflowTime.AddDate(0, 0, -1) })
	_, err = setup.ChangeDailySchedule(t.Context(), tracking.DailyScheduleChange{
		ProjectID: owner, Action: tracking.DailyScheduleSet, LocalTime: "00:00", Timezone: "UTC",
	})
	check(t, err)
	_, err = setup.ChangeDailySchedule(t.Context(), tracking.DailyScheduleChange{ProjectID: owner, Action: tracking.DailyScheduleEnable})
	check(t, err)
	deadline := time.Now().Add(time.Second)
	for {
		entries, err := local.ListInboxEntries(owner, tracking.InboxFilter{}, tracking.PageRequest{})
		check(t, err)
		if len(entries.Items) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not publish the next project's report after a corrupt schedule")
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("daily worker did not stop after cancellation")
	}
}

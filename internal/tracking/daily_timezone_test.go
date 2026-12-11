package tracking

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
)

func TestDailyReportAndScheduleRequireExplicitIANAZone(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "daily-zones.db"))
	now := dailyTestTime(t, "2019-03-11T12:00:00Z")
	local := NewLocal(db, func() time.Time { return now })
	owner := projectID(1)
	createProject(t, local, owner)

	for _, zone := range []string{"localtime", "posixrules", "right", "right/America/New_York", "posix", "posix/America/New_York"} {
		t.Run(zone, func(t *testing.T) {
			_, err := local.ChangeDailySchedule(t.Context(), DailyScheduleChange{
				Action: DailyScheduleSet, ProjectID: owner, Timezone: zone, LocalTime: "02:30",
			})
			assertError(t, err, ErrInvalid)
			_, err = local.QueryDailyReport(t.Context(), DailyReportQuery{ProjectID: owner, Timezone: zone}, flow.Default())
			assertError(t, err, ErrInvalid)
		})
	}
	absent, err := local.GetDailySchedule(owner)
	require(t, err)
	assertEqual(t, absent, DailySchedule{ProjectID: owner})

	for _, test := range []struct {
		zone  string
		start string
		hours time.Duration
	}{
		{"US/Eastern", "2019-03-10T05:00:00Z", 23},
		{"EST5EDT", "2019-03-10T05:00:00Z", 23},
		{"CET", "2019-03-09T23:00:00Z", 24},
		{"GMT", "2019-03-10T00:00:00Z", 24},
		{"UTC", "2019-03-10T00:00:00Z", 24},
	} {
		t.Run(test.zone, func(t *testing.T) {
			schedule := dailySet(t, local, owner, test.zone, "02:30")
			assertEqual(t, schedule.Timezone, test.zone)
			for _, zone := range []string{"", test.zone} {
				report, err := local.QueryDailyReport(t.Context(), DailyReportQuery{
					ProjectID: owner, Timezone: zone, Date: "2019-03-10",
				}, flow.Default())
				require(t, err)
				assertEqual(t, report.Timezone, test.zone)
				assertEqual(t, report.DayStart, dailyTestTime(t, test.start))
				assertEqual(t, report.DayEnd.Sub(report.DayStart), test.hours*time.Hour)
			}
		})
	}
}

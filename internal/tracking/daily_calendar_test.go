package tracking

import (
	"testing"
	"time"
)

func dailyTestTime(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	require(t, err)
	return at
}

func TestDailyCalendarDaysAndDeliveryTimes(t *testing.T) {
	for _, test := range []struct {
		name, zone, date, at, from, to, due string
	}{
		{"spring gap", "America/New_York", "2025-03-09", "02:30", "2025-03-09T05:00:00Z", "2025-03-10T04:00:00Z", "2025-03-09T07:00:00Z"},
		{"repeated minute", "America/New_York", "2025-11-02", "01:30", "2025-11-02T04:00:00Z", "2025-11-03T05:00:00Z", "2025-11-02T05:30:00Z"},
		{"half-hour gap", "Australia/Lord_Howe", "2025-10-05", "02:15", "2025-10-04T13:30:00Z", "2025-10-05T13:00:00Z", "2025-10-04T15:30:00Z"},
		{"midnight gap", "America/Sao_Paulo", "2018-11-04", "00:30", "2018-11-04T03:00:00Z", "2018-11-05T02:00:00Z", "2018-11-04T03:00:00Z"},
		{"date line change", "Pacific/Apia", "2011-12-29", "00:30", "2011-12-29T10:00:00Z", "2011-12-30T10:00:00Z", "2011-12-29T10:30:00Z"},
	} {
		t.Run(test.name, func(t *testing.T) {
			zone, err := dailyLocation(test.zone)
			require(t, err)
			date, err := parseReportDate(test.date)
			require(t, err)
			at, err := parseReportTime(test.at)
			require(t, err)
			day := calendarDay(date, at, zone)
			assertEqual(t, day.split, false)
			assertEqual(t, day.from, dailyTestTime(t, test.from))
			assertEqual(t, day.to, dailyTestTime(t, test.to))
			assertEqual(t, day.due, dailyTestTime(t, test.due))
		})
	}
}

func TestDailySchedulesResolveSkippedDatesAndDisjointReportDays(t *testing.T) {
	apia, err := dailyLocation("Pacific/Apia")
	require(t, err)
	date, err := parseReportDate("2011-12-29")
	require(t, err)
	due := nextDailyDue(date, 10*time.Hour, apia)
	assertEqual(t, due, dailyTestTime(t, "2011-12-30T20:00:00Z"))
	s := DailySchedule{Timezone: "Pacific/Apia", LocalTime: "10:00"}
	next, err := s.dueSlot(due.Add(-time.Nanosecond))
	require(t, err)
	assertEqual(t, next.due, dailyTestTime(t, "2011-12-29T20:00:00Z"))
	assertEqual(t, next.date.Format(reportDateLayout), "2011-12-28")
	next, err = s.dueSlot(due)
	require(t, err)
	assertEqual(t, next.date.Format(reportDateLayout), "2011-12-29")
	s.Timezone = "America/St_Johns"
	_, err = s.dueSlot(dailyTestTime(t, "1988-10-31T14:00:00Z"))
	assertError(t, err, ErrDailyCalendar)
	s.Timezone = "invalid/zone"
	_, err = s.dueSlot(due)
	assertError(t, err, ErrInvalid)
}

func TestDailyCalendarExtrapolatedLeapYearBound(t *testing.T) {
	zone, err := dailyLocation("America/New_York")
	require(t, err)
	date, err := parseReportDate("2040-12-31")
	require(t, err)
	day := calendarDay(date, 3*time.Hour, zone)
	assertEqual(t, day.from, dailyTestTime(t, "2040-12-31T05:00:00Z"))
	assertEqual(t, day.to, dailyTestTime(t, "2041-01-01T05:00:00Z"))
	assertEqual(t, day.due, dailyTestTime(t, "2040-12-31T08:00:00Z"))
}

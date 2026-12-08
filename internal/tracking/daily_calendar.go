package tracking

import (
	"errors"
	"strings"
	"time"
	_ "time/tzdata" // Use IANA rules even when the host has no zoneinfo files.
)

const reportDateLayout = "2006-01-02"
const reportTimeLayout = "15:04"

var ErrDailyCalendar = errors.New("local date has no single UTC interval")

func dailyLocation(zone string) (*time.Location, error) {
	if !reportZoneName(zone) {
		return nil, ErrInvalid
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, ErrInvalid
	}
	return loc, nil
}

func reportZoneName(zone string) bool {
	// System defaults and alternate zoneinfo trees cannot identify a civil calendar.
	switch zone {
	case "Local", "localtime", "posixrules", "posix", "right":
		return false
	}
	return zone != "" && len(zone) <= 128 &&
		!strings.HasPrefix(zone, "posix/") && !strings.HasPrefix(zone, "right/") &&
		!strings.ContainsFunc(zone, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
				r >= '0' && r <= '9' || strings.ContainsRune("/_+-", r))
		}) && zone[0] != '/'
}

func parseReportDate(value string) (time.Time, error) {
	date, err := time.Parse(reportDateLayout, value)
	if err != nil || date.Year() == 0 || date.Format(reportDateLayout) != value {
		return time.Time{}, ErrInvalid
	}
	return date, nil
}

func parseReportTime(value string) (time.Duration, error) {
	clock, err := time.Parse(reportTimeLayout, value)
	if err != nil || clock.Format(reportTimeLayout) != value {
		return 0, ErrInvalid
	}
	return time.Duration(clock.Hour())*time.Hour + time.Duration(clock.Minute())*time.Minute, nil
}

func localDate(at time.Time, loc *time.Location) time.Time {
	year, month, day := at.In(loc).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

type dailyInterval struct {
	from, to, due time.Time
	split         bool
}

// Treat date as a wall-clock label, then intersect it with each constant-offset
// span in UTC. Adjacent pieces form one metrics window. A gap between pieces
// would include a different local date, which one metrics query cannot express.
func calendarDay(date time.Time, at time.Duration, loc *time.Location) dailyInterval {
	next := date.AddDate(0, 0, 1)
	wallTarget := date.Add(at)
	const offsetMargin = 48 * time.Hour // exceeds all IANA UTC offsets
	limit := next.Add(offsetMargin)
	var result dailyInterval
	for cursor := date.Add(-offsetMargin); cursor.Before(limit); {
		local := cursor.In(loc)
		_, offsetSeconds := local.Zone()
		offset := time.Duration(offsetSeconds) * time.Second
		_, end := local.ZoneBounds()
		if end.IsZero() || end.After(limit) {
			end = limit
		}
		// Some extrapolated POSIX rules report a year boundary rather than a
		// change of offset. A stale bound at the end of a leap year continues
		// to the following UTC year under Go's extrapolated standard rule.
		if !end.After(cursor) {
			end = earlierTime(time.Date(cursor.Year()+1, time.January, 1, 0, 0, 0, 0, time.UTC), limit)
		}
		from := laterTime(cursor, date.Add(-offset))
		to := earlierTime(end.UTC(), next.Add(-offset))
		cursor = end.UTC()
		if !from.Before(to) {
			continue
		}
		if result.from.IsZero() {
			result.from = from
		} else if !result.to.Equal(from) {
			result.split = true
		}
		result.to = to
		if candidate := laterTime(from, wallTarget.Add(-offset)); result.due.IsZero() && candidate.Before(to) {
			result.due = candidate
		}
	}
	return result
}

func earlierTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// The instant before the day began identifies its predecessor, even if a
// date-line change skipped one or more labels on the calendar.
func previousReportDay(start time.Time, loc *time.Location) (time.Time, dailyInterval) {
	date := localDate(start.Add(-time.Nanosecond), loc)
	return date, calendarDay(date, 0, loc)
}

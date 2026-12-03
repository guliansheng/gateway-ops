package relay

import (
	"net/url"
	"time"
)

// usageRangeEnd closes yesterday at today's local midnight. The since value
// carries the calendar location chosen by the API range parser.
func usageRangeEnd(rangeName string, since, now time.Time) time.Time {
	if rangeName == "yesterday" && !since.IsZero() {
		return since.AddDate(0, 0, 1)
	}
	return now
}

// setClosedCalendarDates translates an exclusive calendar end into Sub2API's
// inclusive native date contract. The timestamp parameters alone are ignored
// by upstream usage/stats, so yesterday must name only its own date.
func setClosedCalendarDates(query url.Values, since, until time.Time) bool {
	if since.IsZero() || !until.After(since) {
		return false
	}
	location := since.Location()
	start, end := since.In(location), until.In(location)
	if !channelStatisticsIsMidnight(start) || !channelStatisticsIsMidnight(end) || !start.AddDate(0, 0, 1).Equal(end) {
		return false
	}
	zone, err := channelStatisticsCalendarZone(location, since, until)
	if err != nil {
		return false
	}
	query.Set("timezone", zone)
	query.Set("start_date", start.Format(time.DateOnly))
	query.Set("end_date", end.AddDate(0, 0, -1).Format(time.DateOnly))
	return true
}

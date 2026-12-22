package domain

import (
	"fmt"
	"slices"
	"time"
)

// StartOfLocalDay returns the first instant of t's day.
func StartOfLocalDay(t time.Time) time.Time { return LocalDayStart(t, 0) }

// EndOfLocalDay returns the first instant of the day after t's.
func EndOfLocalDay(t time.Time) time.Time { return LocalDayStart(t, 1) }

// LocalDayStart returns the first instant of the day that comes days after
// t's (before it, when negative). Days are counted on the calendar, because
// not all of them last 24 hours.
func LocalDayStart(t time.Time, days int) time.Time {
	y, m, d := t.Date()
	return firstInstant(y, m, d+days, t.Location())
}

// firstInstant is usually midnight, but where daylight saving time starts at
// midnight that day has no 00:00. For a time that does not exist, time.Date
// may answer 23:00 of the day before; the day then starts at the transition.
func firstInstant(y int, m time.Month, d int, loc *time.Location) time.Time {
	midnight := time.Date(y, m, d, 0, 0, 0, 0, loc)
	noon := time.Date(y, m, d, 12, 0, 0, 0, loc)
	if midnight.Day() == noon.Day() {
		return midnight
	}
	_, transition := midnight.ZoneBounds()
	return transition
}

// Start returns the first instant of the day in loc.
func (d Day) Start(loc *time.Location) (time.Time, error) {
	parsed, err := time.Parse(time.DateOnly, string(d))
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: day %q", ErrInvalidSample, d)
	}
	y, m, day := parsed.Date()
	return firstInstant(y, m, day, loc), nil
}

// CoveredTime returns how much of [from, to) the spans cover. Spans overlap
// when the clock was moved back; that time counts once.
func CoveredTime(spans []TimeSpan, from, to time.Time) time.Duration {
	sorted := slices.Clone(spans)
	slices.SortFunc(sorted, func(a, b TimeSpan) int { return a.Start.Compare(b.Start) })

	var total time.Duration
	counted := from // everything before this was already considered
	for _, span := range sorted {
		start, end := span.Start, span.End
		if start.Before(counted) {
			start = counted
		}
		if end.After(to) {
			end = to
		}
		if end.After(start) {
			total += end.Sub(start)
			counted = end
		}
	}
	return total
}

package domain

import (
	"testing"
	"time"
	_ "time/tzdata" // Windows has no time zone database of its own
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// Where daylight saving time starts at midnight, that day has no 00:00: it
// starts at 01:00. Brazil did so until 2019; Chile and Egypt still do.
func TestDayThatStartsAtOne(t *testing.T) {
	for name, noon := range map[string]time.Time{
		"America/Sao_Paulo": time.Date(2018, 11, 4, 12, 0, 0, 0, zone(t, "America/Sao_Paulo")),
		"Africa/Cairo":      time.Date(2026, 4, 24, 12, 0, 0, 0, zone(t, "Africa/Cairo")),
	} {
		start, end := StartOfLocalDay(noon), EndOfLocalDay(noon)
		if DayOf(start) != DayOf(noon) || start.Hour() != 1 {
			t.Errorf("%s: day %s starts at %v", name, DayOf(noon), start)
		}
		if got := end.Sub(start); got != 23*time.Hour {
			t.Errorf("%s: the day lasts %v, want 23h", name, got)
		}
		if got := EndOfLocalDay(noon.AddDate(0, 0, -1)); !got.Equal(start) {
			t.Errorf("%s: the day before ends at %v, want %v", name, got, start)
		}
	}
}

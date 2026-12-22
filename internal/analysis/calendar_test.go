package analysis

import (
	"testing"
	"time"
	_ "time/tzdata" // Windows has no time zone database of its own

	"github.com/Reinaldo-Porfirio/avanet/internal/domain"
)

// An outage across the hour that daylight saving time skips.
func TestOutageAcrossSkippedHour(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 3, 8, 0, 0, 0, 0, loc)
	outage := domain.Outage{Start: day.Add(90 * time.Minute), End: day.Add(150 * time.Minute)} // 01:30 to 03:30

	done := make(chan [hoursInDay]bucket, 1)
	go func() {
		var buckets [hoursInDay]bucket
		applyOutages(&buckets, []domain.Outage{outage}, day, day.Add(23*time.Hour))
		done <- buckets
	}()
	select {
	case buckets := <-done:
		if buckets[1].downtime != 30*time.Minute || buckets[2].downtime != 0 || buckets[3].downtime != 30*time.Minute {
			t.Errorf("downtime = %v, %v, %v; want 30m, 0, 30m", buckets[1].downtime, buckets[2].downtime, buckets[3].downtime)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("never ends")
	}
}

// After the clock is moved back, the new session overlaps the previous one.
func TestOverlappingSessionsAreCountedOnce(t *testing.T) {
	sessions := []domain.TimeSpan{
		{Start: at(8, 0), End: at(12, 0)},
		{Start: at(11, 0), End: at(13, 0)},
		{Start: at(11, 30), End: at(12, 30)},
	}
	if got := domain.CoveredTime(sessions, dayStart, dayEnd); got != 5*time.Hour {
		t.Errorf("covered = %v, want 5h", got)
	}
}

// With no network interface nothing can even be sent, so there is no loss to
// compute; the hour must not look perfect because of that.
func TestHourWithoutNetworkIsNotGood(t *testing.T) {
	b := newDay(t)
	for m := 0; m < 60; m += 5 {
		b.data.Latency = append(b.data.Latency, domain.LatencyRecord{At: at(10, m), Target: "Quad9"})
	}
	for _, id := range []domain.ProfileID{domain.ProfileBasic, domain.ProfileComplete} {
		if got := b.build(id).Hours[10]; got.Grade == domain.QualityGood {
			t.Errorf("%s: hour = %+v, want it not to be good", id, got)
		}
	}
}

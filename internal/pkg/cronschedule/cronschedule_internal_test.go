package cronschedule

import "testing"

// TestNextHorizonDaysIsFullGregorianCycle guards the search window
// against deriving it from time.Time.Sub, whose time.Duration result
// saturates at roughly 292 years: subtracting dates 400 years apart
// yields 106751 days, not a full Gregorian cycle. Any 400 consecutive
// years contain exactly 97 leap days, so the horizon is 146097 days
// regardless of the reference date.
func TestNextHorizonDaysIsFullGregorianCycle(t *testing.T) {
	if nextHorizonDays != 146097 {
		t.Fatalf("nextHorizonDays = %d, want 146097 (400*365+97 leap days); "+
			"106751 would mean the horizon was derived from a saturating time.Duration", nextHorizonDays)
	}
	for _, start := range []struct{ year, month int }{
		{2000, 1},
		{2026, 12},
		{2097, 3},
		{2400, 2},
	} {
		days := 0
		year, month := start.year, start.month
		for range 400 * 12 {
			days += daysInMonth(year, month)
			month++
			if month > 12 {
				month = 1
				year++
			}
		}
		if days != nextHorizonDays {
			t.Errorf("days in 400 years from %04d-%02d = %d, want nextHorizonDays %d",
				start.year, start.month, days, nextHorizonDays)
		}
	}
}

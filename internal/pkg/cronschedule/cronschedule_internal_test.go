package cronschedule

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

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

// TestTimezoneIndexCollisionDetection pins the lowercase index builder:
// names folding to the same lowercase form may merge only when they
// denote the same canonical zone; a collision denoting two zones is a
// generated-data error and panics instead of silently picking one.
func TestTimezoneIndexCollisionDetection(t *testing.T) {
	index := mustBuildTimezoneIndex(
		[]string{"America/New_York", "UTC"},
		map[string]string{"US/Eastern": "America/New_York", "Etc/UTC": "UTC"},
	)
	for lower, want := range map[string]string{
		"america/new_york": "America/New_York",
		"us/eastern":       "America/New_York",
		"utc":              "UTC",
		"etc/utc":          "UTC",
	} {
		if got := index[lower]; got != want {
			t.Errorf("index[%q] = %q, want %q", lower, got, want)
		}
	}
	// Same lowercase form, same canonical zone: merges.
	index = mustBuildTimezoneIndex(
		[]string{"UTC"},
		map[string]string{"utc": "UTC"},
	)
	if got := index["utc"]; got != "UTC" {
		t.Errorf("merged index[utc] = %q, want UTC", got)
	}
	// Same lowercase form, different canonical zones: panics, whether
	// the collision is canonical against alias or alias against alias.
	for _, build := range []func() map[string]string{
		func() map[string]string {
			return mustBuildTimezoneIndex(
				[]string{"America/New_York"},
				map[string]string{"america/new_york": "America/Chicago"},
			)
		},
		func() map[string]string {
			return mustBuildTimezoneIndex(
				nil,
				map[string]string{"US/Eastern": "America/New_York", "us/eastern": "America/Chicago"},
			)
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("mustBuildTimezoneIndex with lowercase collision did not panic")
				}
			}()
			build()
		}()
	}
}

// TestTimezoneCanonicalNamesMatchManifest pins the generated canonical
// name table to the shared manifest exactly, so a stale extra name
// cannot keep resolving after the manifest drops it (the external
// alignment test covers missing names through lowercase resolution).
func TestTimezoneCanonicalNamesMatchManifest(t *testing.T) {
	contents, err := os.ReadFile("../../../scripts/timezone/timezone-manifest.json")
	if err != nil {
		t.Fatalf("read timezone manifest: %v", err)
	}
	var manifest struct {
		Canonical []string `json:"canonical"`
	}
	if err := json.Unmarshal(contents, &manifest); err != nil {
		t.Fatalf("parse timezone manifest: %v", err)
	}
	if !slices.Equal(timezoneCanonicalNames, manifest.Canonical) {
		t.Errorf("timezoneCanonicalNames has %d names, manifest has %d; regenerate timezone_canonical.go from scripts/timezone/timezone-manifest.json",
			len(timezoneCanonicalNames), len(manifest.Canonical))
	}
}

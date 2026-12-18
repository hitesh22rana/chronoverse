package cronschedule_test

import (
	"testing"
	"time"

	"github.com/hitesh22rana/chronoverse/internal/pkg/cronschedule"
)

// BenchmarkParseAndNextAfterWorstCases covers schedules whose occurrence
// search walks the full horizon or a long gap: an hour that falls in a
// daylight-saving gap every year, a leap day pinned to a weekday across
// a non-leap century, a date that never exists, and a dense schedule.
func BenchmarkParseAndNextAfterWorstCases(b *testing.B) {
	utc := time.UTC
	cases := []struct {
		name       string
		expression string
		timezone   string
		after      time.Time
		// wantErr marks the never-occurring cases, whose searches walk
		// the full horizon and reject.
		wantErr bool
	}{
		{
			// The first Sunday of October is when Australia/Sydney
			// springs forward 02:00 to 03:00, so hour 2 never occurs
			// on a matching day and the search walks all 400 years.
			name:       "all-gap hour Sydney",
			expression: "* 2 1-7 10 */7",
			timezone:   "Australia/Sydney",
			after:      time.Date(2026, 1, 1, 0, 0, 0, 0, utc),
			wantErr:    true,
		},
		{
			name:       "leap day Sunday across non-leap century",
			expression: "0 0 29 2 */7",
			timezone:   "UTC",
			after:      time.Date(2088, 2, 29, 0, 0, 0, 0, utc),
		},
		{
			name:       "never occurring April 31",
			expression: "0 0 31 4 *",
			timezone:   "UTC",
			after:      time.Date(2026, 1, 1, 0, 0, 0, 0, utc),
			wantErr:    true,
		},
		{
			name:       "dense every minute",
			expression: "* * * * *",
			timezone:   "UTC",
			after:      time.Date(2026, 1, 1, 0, 0, 0, 0, utc),
		},
		{
			name:       "dense every minute late in day",
			expression: "* * * * *",
			timezone:   "America/New_York",
			after:      time.Date(2026, 1, 1, 23, 59, 0, 0, utc),
		},
		{
			name:       "Winnipeg midnight",
			expression: "0 0 * * *",
			timezone:   "America/Winnipeg",
			after:      time.Date(2026, 3, 8, 6, 0, 0, 0, utc),
		},
	}
	for _, tc := range cases {
		b.Run("Parse/"+tc.name, func(b *testing.B) {
			for b.Loop() {
				if _, err := cronschedule.Parse(tc.expression, tc.timezone); (err != nil) != tc.wantErr {
					b.Fatalf("Parse(%q, %q) error = %v, wantErr %v", tc.expression, tc.timezone, err, tc.wantErr)
				}
			}
		})
		b.Run("NextAfter/"+tc.name, func(b *testing.B) {
			for b.Loop() {
				if _, err := cronschedule.NextAfter(tc.expression, tc.timezone, tc.after); (err != nil) != tc.wantErr {
					b.Fatalf("NextAfter(%q, %q) error = %v, wantErr %v", tc.expression, tc.timezone, err, tc.wantErr)
				}
			}
		})
	}
}

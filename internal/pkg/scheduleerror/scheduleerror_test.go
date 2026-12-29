package scheduleerror_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hitesh22rana/wallcron"

	"github.com/hitesh22rana/chronoverse/internal/pkg/scheduleerror"
)

func TestMessageTranslatesWallcronVocabulary(t *testing.T) {
	t.Parallel()
	noOccurrence := func() error {
		parsed, err := wallcron.Parse("0 0 30 2 *", "UTC")
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		return parsed.ValidateAt(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	}()
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"sentinel only", wallcron.ErrInvalidExpression, "invalid expression"},
		{
			"unknown timezone", mustErr(wallcron.Parse("0 9 * * *", "America/New_Zone")),
			`timezone "America/New_Zone" is not a supported timezone`,
		},
		{
			"seconds field", mustErr(wallcron.Parse("0 0 9 * * *", "UTC")),
			"cron expression must have exactly five fields (minute hour day-of-month month day-of-week); seconds fields are not supported",
		},
		{
			"every descriptor", mustErr(wallcron.Parse("@every 1h", "UTC")),
			"@every is not supported; use a five-field cron expression, or a descriptor such as @daily",
		},
		{"no occurrence", noOccurrence, "has no occurrence after"},
		{
			"unavailable", fmt.Errorf("%w: timezone %q: open zoneinfo: no such file",
				wallcron.ErrTimezoneUnavailable, "UTC"),
			"timezone data is unavailable on the server",
		},
		{"other wallcron wording", errors.New("wallcron: something else"), "something else"},
		{"unrelated", errors.New("plain failure"), "plain failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := scheduleerror.Message(tc.err)
			if tc.name == "no occurrence" {
				if !strings.Contains(got, tc.want) {
					t.Fatalf("Message(%v) = %q, want containing %q", tc.err, got, tc.want)
				}
			} else if got != tc.want {
				t.Fatalf("Message(%v) = %q, want %q", tc.err, got, tc.want)
			}
			for _, leaked := range []string{"wallcron", "Options.Seconds", "search horizon", "catalog ("} {
				if strings.Contains(got, leaked) {
					t.Fatalf("Message(%v) = %q leaks %q", tc.err, got, leaked)
				}
			}
		})
	}
}

func mustErr(_ any, err error) error {
	if err == nil {
		panic("expected error")
	}
	return err
}

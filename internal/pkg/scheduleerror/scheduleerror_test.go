package scheduleerror_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hitesh22rana/wallcron"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
		{
			"tz prefix", mustErr(wallcron.Parse("TZ=UTC 0 9 * * *", "UTC")),
			"cron expression must not contain a TZ= or CRON_TZ= prefix; set the timezone field instead",
		},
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

func TestStatusMapsUnavailableToUnavailableCode(t *testing.T) {
	t.Parallel()
	unavailable := fmt.Errorf("%w: timezone %q: open zoneinfo: no such file",
		wallcron.ErrTimezoneUnavailable, "UTC")
	err := scheduleerror.Status("invalid schedule", unavailable)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("Status(unavailable) code = %s, want Unavailable: %v", status.Code(err), err)
	}
	if got, want := status.Convert(err).Message(),
		"invalid schedule: timezone data is unavailable on the server"; got != want {
		t.Fatalf("Status(unavailable) message = %q, want %q", got, want)
	}
	err = scheduleerror.Status("invalid schedule", mustErr(wallcron.Parse("0 9 * * *", "America/New_Zone")))
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("Status(invalid) code = %s, want InvalidArgument: %v", status.Code(err), err)
	}
}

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
		{
			"no occurrence", noOccurrence,
			`cron expression "0 0 30 2 *" has no occurrence after ` +
				`2026-01-01T00:00:00Z in timezone UTC; check the ` +
				`scheduled time as well as the day-of-month and month fields`,
		},
		{
			"no occurrence before",
			fmt.Errorf("%w: cron expression %q has no occurrence within "+
				"the search horizon before 2026-01-01T00:00:00Z in "+
				"timezone UTC; check the scheduled time as well as the "+
				"day-of-month and month fields",
				wallcron.ErrNoOccurrence, "0 0 30 2 *"),
			`cron expression "0 0 30 2 *" has no occurrence before ` +
				`2026-01-01T00:00:00Z in timezone UTC; check the ` +
				`scheduled time as well as the day-of-month and month fields`,
		},
		{
			"six fields with seconds option",
			fmt.Errorf("%w: cron expression with Options.Seconds must "+
				"have exactly six fields (second minute hour "+
				"day-of-month month day-of-week)",
				wallcron.ErrInvalidExpression),
			"cron expression must have exactly six fields (second " +
				"minute hour day-of-month month day-of-week)",
		},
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
			if got != tc.want {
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

func TestMessagePreservesQuotedOffendingInput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			"timezone named like the guidance",
			mustErr(wallcron.Parse("0 9 * * *", "use the timezone argument")),
			`timezone "use the timezone argument" is not a supported timezone`,
		},
		{
			"descriptor named like the guidance",
			mustErr(wallcron.Parse("@use the timezone argument", "UTC")),
			`invalid cron expression "@use the timezone argument": unrecognized descriptor`,
		},
		{
			"timezone named like the catalog suffix",
			mustErr(wallcron.Parse("0 9 * * *",
				"x is not in the wallcron catalog (catalog 2026f)")),
			`timezone "x is not in the wallcron catalog (catalog 2026f)" ` +
				`is not a supported timezone`,
		},
		{
			"timezone named like an unclosed catalog suffix",
			mustErr(wallcron.Parse("0 9 * * *",
				"x is not in the wallcron catalog (catalog foo")),
			`timezone "x is not in the wallcron catalog (catalog foo" ` +
				`is not a supported timezone`,
		},
		{
			"descriptor named like the seconds guidance",
			mustErr(wallcron.Parse("@a seconds field needs Options.Seconds", "UTC")),
			`invalid cron expression "@a seconds field needs Options.Seconds": ` +
				`unrecognized descriptor`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := scheduleerror.Message(tc.err); got != tc.want {
				t.Fatalf("Message(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

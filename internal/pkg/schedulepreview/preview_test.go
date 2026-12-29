//nolint:testpackage // Tests the error classification internals.
package schedulepreview

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/hitesh22rana/wallcron"
)

func TestEvaluateNextOccurrence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		expression string
		timezone   string
		after      string
		wantNext   string
		wantOffset int
		wantZone   string
	}{
		{
			name: "daily in a named zone", expression: "0 9 * * MON-FRI",
			timezone: "America/New_York", after: "2026-03-06T15:00:00Z",
			wantNext: "2026-03-09T13:00:00Z", wantOffset: -14400, wantZone: "America/New_York",
		},
		{
			name: "empty timezone means UTC", expression: "@daily",
			timezone: "", after: "2026-01-01T00:00:00Z",
			wantNext: "2026-01-02T00:00:00Z", wantOffset: 0, wantZone: "UTC",
		},
		{
			name: "alias canonicalizes", expression: "0 0 * * *",
			timezone: "us/eastern", after: "2026-01-01T00:00:00Z",
			wantNext: "2026-01-01T05:00:00Z", wantOffset: -18000, wantZone: "America/New_York",
		},
		{
			// A star schedule fires at both instants of the repeated
			// fall-back wall time, so the second 01:00 is next.
			name: "fall-back fold repeats for a star schedule", expression: "0 * * * *",
			timezone: "America/New_York", after: "2026-11-01T05:30:00Z",
			wantNext: "2026-11-01T06:00:00Z", wantOffset: -18000, wantZone: "America/New_York",
		},
		{
			// A fixed-time schedule fires once, at the first instant,
			// so from inside the second fold the next run is tomorrow.
			name: "fall-back fold fires once for a fixed schedule", expression: "30 1 * * *",
			timezone: "America/New_York", after: "2026-11-01T06:15:00Z",
			wantNext: "2026-11-02T06:30:00Z", wantOffset: -18000, wantZone: "America/New_York",
		},
		{
			name: "spring-forward gap is skipped", expression: "30 2 * * *",
			timezone: "America/New_York", after: "2026-03-08T05:00:00Z",
			wantNext: "2026-03-09T06:30:00Z", wantOffset: -14400, wantZone: "America/New_York",
		},
		{
			// Pacific/Apia skipped 2011-12-30 entirely when it moved
			// across the date line, so December 30 never occurs there
			// and the next yearly occurrence is a year later.
			name: "skipped calendar day", expression: "0 0 30 12 *",
			timezone: "Pacific/Apia", after: "2011-12-29T11:00:00Z",
			wantNext: "2012-12-29T10:00:00Z", wantOffset: 50400, wantZone: "Pacific/Apia",
		},
		{
			// Paraguay stayed on permanent daylight time from
			// tzdata 2024b, so 09:00 in Asuncion is 12:00 UTC. A
			// browser with stale Intl rules renders that instant
			// as 08:00; the offset in the response is what lets
			// the dashboard render 09:00 from the preview's own
			// timezone data instead.
			name: "permanent daylight time offset", expression: "0 9 * * *",
			timezone: "America/Asuncion", after: "2027-07-01T00:00:00Z",
			wantNext: "2027-07-01T12:00:00Z", wantOffset: -10800, wantZone: "America/Asuncion",
		},
		{
			name: "sparse leap-day Sunday", expression: "0 0 29 2 */7",
			timezone: "UTC", after: "2032-03-01T00:00:00Z",
			wantNext: "2060-02-29T00:00:00Z", wantOffset: 0, wantZone: "UTC",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Evaluate(Request{Expression: tc.expression, Timezone: tc.timezone, After: tc.after})
			if !got.OK || got.Next != tc.wantNext || got.Timezone != tc.wantZone ||
				got.NextOffsetSeconds == nil || *got.NextOffsetSeconds != tc.wantOffset {
				t.Errorf("Evaluate(%q, %q, %q) = %+v, want next %q offset %d in %q",
					tc.expression, tc.timezone, tc.after, got, tc.wantNext, tc.wantOffset, tc.wantZone)
			}
		})
	}
}

func TestEvaluateFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		request    Request
		wantKind   Kind
		wantInText string
	}{
		{
			name: "malformed after",
			request: Request{
				Expression: "0 9 * * *", Timezone: "UTC", After: "tomorrow",
			},
			wantKind: KindInvalidRequest, wantInText: "RFC 3339",
		},
		{
			name: "invalid expression",
			request: Request{
				Expression: "60 * * * *", Timezone: "UTC", After: "2026-01-01T00:00:00Z",
			},
			wantKind: KindInvalidExpression, wantInText: "minute",
		},
		{
			name: "unknown timezone",
			request: Request{
				Expression: "0 9 * * *", Timezone: "America/New_Zone", After: "2026-01-01T00:00:00Z",
			},
			wantKind: KindInvalidTimezone, wantInText: "not a supported timezone",
		},
		{
			name: "calendar impossible",
			request: Request{
				Expression: "0 0 30 2 *", Timezone: "UTC", After: "2026-01-01T00:00:00Z",
			},
			wantKind: KindNoOccurrence, wantInText: "no occurrence",
		},
		{
			// Every occurrence falls in Sydney's spring-forward gap:
			// a calendar occurrence exists, but never in this zone.
			name: "all occurrences in a spring-forward gap",
			request: Request{
				Expression: "30 2 */100 10 */7", Timezone: "Australia/Sydney",
				After: "2026-01-01T00:00:00Z",
			},
			wantKind: KindNoOccurrence, wantInText: "no occurrence",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Evaluate(tc.request)
			if got.OK || got.ErrorKind != tc.wantKind {
				t.Errorf("Evaluate(%+v) = %+v, want kind %q", tc.request, got, tc.wantKind)
			}
			if !strings.Contains(got.Message, tc.wantInText) {
				t.Errorf("Evaluate(%+v) message = %q, want it to contain %q",
					tc.request, got.Message, tc.wantInText)
			}
			if strings.Contains(got.Message, "wallcron") {
				t.Errorf("Evaluate(%+v) message leaks library vocabulary: %q", tc.request, got.Message)
			}
		})
	}
}

func TestClassifyAndErrorResponse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err      error
		wantKind Kind
	}{
		{fmt.Errorf("%w: detail", wallcron.ErrInvalidExpression), KindInvalidExpression},
		{fmt.Errorf("%w: detail", wallcron.ErrInvalidTimezone), KindInvalidTimezone},
		{fmt.Errorf("%w: detail", wallcron.ErrTimezoneUnavailable), KindTimezoneUnavailable},
		{fmt.Errorf("%w: detail", wallcron.ErrNoOccurrence), KindNoOccurrence},
		{fmt.Errorf("%w: detail", wallcron.ErrInvalidSchedule), KindInvalid},
		{errors.New("unrelated"), KindInvalid},
	} {
		if got := classify(tc.err); got != tc.wantKind {
			t.Errorf("classify(%v) = %q, want %q", tc.err, got, tc.wantKind)
		}
	}
	unavailable := errorResponse(fmt.Errorf("%w: %q", wallcron.ErrTimezoneUnavailable, "UTC"))
	if unavailable.ErrorKind != KindTimezoneUnavailable ||
		unavailable.Message != "timezone data is unavailable in the schedule preview" {
		t.Errorf("errorResponse(unavailable) = %+v", unavailable)
	}
}

func TestHandleJSON(t *testing.T) {
	t.Parallel()
	var ok Response
	payload := HandleJSON(`{"expression":"*/15 * * * *","timezone":"UTC","after":"2026-01-01T00:07:30Z"}`)
	if err := json.Unmarshal([]byte(payload), &ok); err != nil {
		t.Fatalf("HandleJSON success payload %q does not decode: %v", payload, err)
	}
	if !ok.OK || ok.Next != "2026-01-01T00:15:00Z" || ok.Timezone != "UTC" ||
		ok.NextOffsetSeconds == nil || *ok.NextOffsetSeconds != 0 {
		t.Errorf("HandleJSON success = %+v", ok)
	}

	var bad Response
	payload = HandleJSON("not json")
	if err := json.Unmarshal([]byte(payload), &bad); err != nil {
		t.Fatalf("HandleJSON failure payload %q does not decode: %v", payload, err)
	}
	if bad.OK || bad.ErrorKind != KindInvalidRequest {
		t.Errorf("HandleJSON malformed = %+v, want kind %q", bad, KindInvalidRequest)
	}
}

// TestCronExpressionCasesMatchWallcron pins the shared
// differential fixture the dashboard presentation parser is
// tested against (cron-expression-cases.json) to the wallcron
// grammar, so a wallcron upgrade that changes the grammar fails
// here until the TypeScript parser and the fixture catch up,
// instead of the form and the server silently disagreeing.
func TestCronExpressionCasesMatchWallcron(t *testing.T) {
	t.Parallel()
	contents, err := os.ReadFile(
		"../../../dashboard/src/features/workflows/cron-expression-cases.json",
	)
	if err != nil {
		t.Fatalf("read cron expression cases: %v", err)
	}
	var cases struct {
		Valid   []string `json:"valid"`
		Invalid []string `json:"invalid"`
	}
	if err := json.Unmarshal(contents, &cases); err != nil {
		t.Fatalf("parse cron expression cases: %v", err)
	}
	if len(cases.Valid) == 0 || len(cases.Invalid) == 0 {
		t.Fatal("cron expression cases must cover valid and invalid expressions")
	}
	for _, expression := range cases.Valid {
		if _, err := wallcron.Parse(expression, "UTC"); err != nil {
			t.Errorf("wallcron.Parse(%q) = %v, fixture says valid", expression, err)
		}
	}
	for _, expression := range cases.Invalid {
		if _, err := wallcron.Parse(expression, "UTC"); err == nil {
			t.Errorf("wallcron.Parse(%q) succeeded, fixture says invalid", expression)
		}
	}
}

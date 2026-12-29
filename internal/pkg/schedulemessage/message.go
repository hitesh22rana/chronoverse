// Package schedulemessage translates wallcron errors into Chronoverse
// wording for user-facing schedule validation failures, so library
// vocabulary (sentinel prefixes, option names, catalog versions) does
// not leak into API error bodies or the dashboard schedule preview.
// The useful detail wallcron attaches (the offending field, value or
// timezone) is preserved. It is separate from scheduleerror, which
// adds the gRPC status mapping, so the WebAssembly preview bridge can
// reuse the wording without linking the gRPC stack into the browser
// bundle.
package schedulemessage

import (
	"errors"
	"regexp"
	"strings"

	"github.com/hitesh22rana/wallcron"
)

// Translations are anchored to the library-generated parts of each
// diagnostic (exact fixed sentences, or a terminal suffix), never
// applied as blanket replacements over the whole message: quoted
// offending input can contain the same phrases and must be reported
// back unchanged.
var (
	catalogSuffix = regexp.MustCompile(
		`^(timezone "(?:\\.|[^"\\])*") is not in the wallcron ` +
			`catalog \(catalog [^)]+\)$`,
	)
	noOccurrence = regexp.MustCompile(
		`(" has no occurrence) within the search horizon (after|before)` +
			`( \S+ in timezone \S+; check the scheduled time as well as ` +
			`the day-of-month and month fields)$`,
	)
)

// fixedMessages rewrites wallcron diagnostics that carry no quoted
// input, matched as whole messages after the sentinel prefix is
// stripped.
var fixedMessages = map[string]string{
	"cron expression must not contain a TZ= or CRON_TZ= prefix; " +
		"use the timezone argument": "cron expression must not contain " +
		"a TZ= or CRON_TZ= prefix; set the timezone field instead",
	"@every is not supported; use a five-field cron expression, " +
		"a six-field one with Options.Seconds, or a descriptor " +
		"such as @daily": "@every is not supported; use a five-field " +
		"cron expression, or a descriptor such as @daily",
	"cron expression must have exactly five fields (minute hour " +
		"day-of-month month day-of-week); a seconds field needs " +
		"Options.Seconds": "cron expression must have exactly five " +
		"fields (minute hour day-of-month month day-of-week); " +
		"seconds fields are not supported",
	"cron expression with Options.Seconds must have exactly six " +
		"fields (second minute hour day-of-month month " +
		"day-of-week)": "cron expression must have exactly six " +
		"fields (second minute hour day-of-month month day-of-week)",
}

// Message returns the Chronoverse wording for a wallcron schedule
// error. It returns an empty string for a nil error.
func Message(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, wallcron.ErrTimezoneUnavailable) {
		return "timezone data is unavailable on the server"
	}
	message := err.Error()
	for _, sentinel := range []error{
		wallcron.ErrInvalidExpression,
		wallcron.ErrInvalidTimezone,
		wallcron.ErrNoOccurrence,
		wallcron.ErrInvalidSchedule,
		wallcron.ErrInvalidOptions,
	} {
		if errors.Is(err, sentinel) {
			message = strings.TrimPrefix(message, sentinel.Error()+": ")
			break
		}
	}
	message = strings.TrimPrefix(message, "wallcron: ")
	if fixed, ok := fixedMessages[message]; ok {
		return fixed
	}
	message = catalogSuffix.ReplaceAllString(
		message, "$1 is not a supported timezone",
	)
	message = noOccurrence.ReplaceAllString(message, "$1 $2$3")
	return strings.TrimSpace(message)
}

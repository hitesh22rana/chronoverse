// Package scheduleerror translates wallcron errors into Chronoverse
// wording for user-facing schedule validation failures, so library
// vocabulary (sentinel prefixes, option names, catalog versions) does
// not leak into API error bodies. The useful detail wallcron attaches
// (the offending field, value or timezone) is preserved.
package scheduleerror

import (
	"errors"
	"regexp"
	"strings"

	"github.com/hitesh22rana/wallcron"
)

var catalogVersion = regexp.MustCompile(` is not in the wallcron catalog \(catalog [^)]+\)`)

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
	message = catalogVersion.ReplaceAllString(message, " is not a supported timezone")
	message = strings.ReplaceAll(message,
		"a seconds field needs Options.Seconds", "seconds fields are not supported")
	message = strings.ReplaceAll(message, "a six-field one with Options.Seconds, ", "")
	message = strings.ReplaceAll(message, "cron expression with Options.Seconds must", "cron expression must")
	message = strings.ReplaceAll(message, "within the search horizon after", "after")
	message = strings.ReplaceAll(message, "within the search horizon before", "before")
	return strings.TrimSpace(message)
}

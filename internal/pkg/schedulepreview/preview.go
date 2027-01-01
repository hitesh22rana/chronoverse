// Package schedulepreview is the pure logic behind the dashboard
// schedule preview. The dashboard compiles this package, through
// cmd/wallcron-wasm, to WebAssembly and runs it in a web worker, so
// the preview's occurrence semantics are the wallcron library's, the
// same engine and version the server uses, instead of a second
// implementation in TypeScript. The preview is still advisory: the
// WebAssembly binary embeds Go's timezone data, while the server
// reads its deployment image's tzdata package, so around a
// timezone-rule change the two can disagree and the server result on
// save is authoritative.
package schedulepreview

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/hitesh22rana/wallcron"

	"github.com/hitesh22rana/chronoverse/internal/pkg/schedulemessage"
)

// Kind classifies a failed preview so the dashboard can tell a
// schedule that never occurs (an advisory warning, saving stays
// allowed) from an invalid expression or timezone and from a preview
// that could not be computed at all.
type Kind string

// Preview failure kinds, mirrored by the dashboard worker protocol.
const (
	KindInvalidRequest      Kind = "invalid_request"
	KindInvalidExpression   Kind = "invalid_expression"
	KindInvalidTimezone     Kind = "invalid_timezone"
	KindTimezoneUnavailable Kind = "timezone_unavailable"
	KindNoOccurrence        Kind = "no_occurrence"
	KindInvalid             Kind = "invalid"
)

// Request is one preview evaluation: the next occurrence of
// Expression in Timezone (empty means UTC) strictly after After, an
// RFC 3339 timestamp.
type Request struct {
	Expression string `json:"expression"`
	Timezone   string `json:"timezone"`
	After      string `json:"after"`
}

// Response is the preview result. On success Next is the next
// occurrence as an RFC 3339 timestamp in UTC, NextOffsetSeconds is
// the schedule timezone's UTC offset at that instant, and Timezone
// is the canonical timezone name. The offset travels with the
// instant so the dashboard renders wall-clock time from the
// preview's embedded timezone data, never from the browser's Intl
// rules, which can be stale for a recognized zone after a rule
// change and would render a different local time for the same
// instant. On failure ErrorKind classifies the failure and Message
// carries Chronoverse wording, never library vocabulary.
type Response struct {
	OK                bool   `json:"ok"`
	Next              string `json:"next,omitempty"`
	NextOffsetSeconds *int   `json:"nextOffsetSeconds,omitempty"`
	Timezone          string `json:"timezone,omitempty"`
	ErrorKind         Kind   `json:"errorKind,omitempty"`
	Message           string `json:"message,omitempty"`
}

// Evaluate computes the preview for one request.
func Evaluate(request Request) Response {
	after, err := time.Parse(time.RFC3339Nano, request.After)
	if err != nil {
		return Response{
			ErrorKind: KindInvalidRequest,
			Message:   "after must be an RFC 3339 timestamp",
		}
	}
	parsed, err := wallcron.Parse(request.Expression, request.Timezone)
	if err != nil {
		return errorResponse(err)
	}
	// ValidateAt carries the no-occurrence error Next alone cannot
	// express (it returns the zero time), so the classified error
	// survives parsing once instead of re-parsing through NextAfter.
	if err := parsed.ValidateAt(after); err != nil {
		return errorResponse(err)
	}
	next := parsed.Next(after)
	_, offsetSeconds := next.In(parsed.Location()).Zone()
	return Response{
		OK:                true,
		Next:              next.UTC().Format(time.RFC3339Nano),
		NextOffsetSeconds: &offsetSeconds,
		Timezone:          parsed.Timezone(),
	}
}

// HandleJSON evaluates one JSON-encoded Request and returns the
// JSON-encoded Response. It is the whole surface the WebAssembly
// entrypoint exposes to the worker, so malformed input is a
// classified response, never a panic across the bridge.
func HandleJSON(payload string) string {
	var request Request
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return marshal(&Response{
			ErrorKind: KindInvalidRequest,
			Message:   "preview request must be a JSON object",
		})
	}
	response := Evaluate(request)
	return marshal(&response)
}

func marshal(response *Response) string {
	//nolint:errcheck // json.Marshal of a struct of strings and a bool cannot fail.
	data, _ := json.Marshal(response)
	return string(data)
}

func errorResponse(err error) Response {
	kind := classify(err)
	message := schedulemessage.Message(err)
	if kind == KindTimezoneUnavailable {
		// The shared wording names the server; here the missing data
		// is the preview's embedded timezone database.
		message = "timezone data is unavailable in the schedule preview"
	}
	return Response{ErrorKind: kind, Message: message}
}

func classify(err error) Kind {
	switch {
	case errors.Is(err, wallcron.ErrInvalidExpression):
		return KindInvalidExpression
	case errors.Is(err, wallcron.ErrInvalidTimezone):
		return KindInvalidTimezone
	case errors.Is(err, wallcron.ErrTimezoneUnavailable):
		return KindTimezoneUnavailable
	case errors.Is(err, wallcron.ErrNoOccurrence):
		return KindNoOccurrence
	default:
		return KindInvalid
	}
}

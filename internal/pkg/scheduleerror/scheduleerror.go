// Package scheduleerror maps wallcron errors to gRPC statuses at API
// boundaries. The wording itself lives in schedulemessage, which the
// WebAssembly schedule preview also uses; this package adds only the
// status mapping, so the browser bundle does not link gRPC.
package scheduleerror

import (
	"errors"

	"github.com/hitesh22rana/wallcron"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/schedulemessage"
)

// Message returns the Chronoverse wording for a wallcron schedule
// error. It returns an empty string for a nil error.
func Message(err error) string {
	return schedulemessage.Message(err)
}

// Status returns the gRPC status for a wallcron schedule error at an
// API boundary, prefixed with the boundary's context. A catalog zone
// the runtime cannot load is a server-side data failure the client
// cannot fix, so it maps to Unavailable instead of InvalidArgument.
func Status(prefix string, err error) error {
	if errors.Is(err, wallcron.ErrTimezoneUnavailable) {
		return status.Errorf(codes.Unavailable, "%s: %s", prefix, Message(err))
	}
	return status.Errorf(codes.InvalidArgument, "%s: %s", prefix, Message(err))
}

package schedulemessage_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hitesh22rana/wallcron"

	"github.com/hitesh22rana/chronoverse/internal/pkg/schedulemessage"
)

func TestMessage(t *testing.T) {
	t.Parallel()
	if got := schedulemessage.Message(nil); got != "" {
		t.Errorf("Message(nil) = %q, want empty", got)
	}
	unavailable := fmt.Errorf("%w: %q", wallcron.ErrTimezoneUnavailable, "UTC")
	if got := schedulemessage.Message(unavailable); got != "timezone data is unavailable on the server" {
		t.Errorf("Message(unavailable) = %q", got)
	}
	_, err := wallcron.Parse("0 9 * * *", "America/New_Zone")
	if err == nil {
		t.Fatal("Parse with unknown timezone succeeded")
	}
	got := schedulemessage.Message(err)
	if !strings.Contains(got, "is not a supported timezone") || strings.Contains(got, "wallcron") {
		t.Errorf("Message(unknown timezone) = %q", got)
	}
	if got := schedulemessage.Message(errors.New("wallcron: something else")); got != "something else" {
		t.Errorf("Message(other) = %q", got)
	}
}

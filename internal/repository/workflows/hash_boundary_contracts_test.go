//nolint:testpackage // Pins canonical persisted workflow hashes.
package workflows

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWorkflowHashGoldenValue(t *testing.T) {
	t.Parallel()
	fields := map[string]any{
		"workflow_id": "550e8400-e29b-41d4-a716-446655440000", "user_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "name": "workflow",
		"payload": `{ "timeout": 5, "endpoint": "https://example.com" }`, "schedule": map[string]any{"cron_expression": "0 * * * *", "timezone": "UTC"}, "max_consecutive_job_failures_allowed": int32(3),
	}
	hash, err := workflowRequestHash(fields)
	require.NoError(t, err)
	// The nested schedule enters the hash in canonical form under the
	// schedule key (see
	// TestWorkflowRequestHashCanonicalizesSchedule), so equivalent
	// spellings replay instead of conflicting.
	require.Equal(t, "34257a56fe9497b54711a17c77a4511d720fae5e2f172964ba923280a7704cdc", hash)
	require.Equal(t, `{ "timeout": 5, "endpoint": "https://example.com" }`, fields["payload"])
	require.Equal(t, "550e8400-e29b-41d4-a716-446655440000", fields["workflow_id"])
}

func TestWorkflowHashRejectsInvalidPayloadAndUnserializableScalar(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fields map[string]any
		code   codes.Code
	}{
		{map[string]any{"payload": "{"}, codes.InvalidArgument},
		{map[string]any{"schedule": map[string]any{"cron_expression": math.Inf(1)}}, codes.Internal},
	} {
		hash, err := workflowRequestHash(tc.fields)
		require.Equal(t, tc.code, status.Code(err))
		require.Empty(t, hash)
	}
}

//nolint:testpackage // Tests unexported timestamp formatting via ToProto.
package workflows

import (
	"database/sql"
	"testing"
	"time"
)

func TestScheduleQuiescedAtToProto(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	quiesced := sql.NullTime{Time: at, Valid: true}
	if got := (&GetWorkflowResponse{ScheduleQuiescedAt: quiesced}).ToProto().GetScheduleQuiescedAt(); got != at.Format(time.RFC3339Nano) {
		t.Fatalf("GetWorkflowResponse quiesced = %q", got)
	}
	if got := (&GetWorkflowByIDResponse{}).ToProto().GetScheduleQuiescedAt(); got != "" {
		t.Fatalf("unset quiesced = %q, want empty", got)
	}
	if got := (&GetWorkflowMetadataResponse{ScheduleQuiescedAt: quiesced}).ToProto().GetScheduleQuiescedAt(); got == "" {
		t.Fatal("metadata quiesced empty")
	}
	list := (&ListWorkflowsResponse{Workflows: []*WorkflowByUserIDResponse{{ScheduleQuiescedAt: quiesced}}}).ToProto()
	if list.GetWorkflows()[0].GetScheduleQuiescedAt() == "" {
		t.Fatal("list quiesced empty")
	}
}

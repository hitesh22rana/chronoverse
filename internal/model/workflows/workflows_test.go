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

func TestScheduleProtoRoundTrip(t *testing.T) {
	t.Parallel()
	schedule := Schedule{CronExpression: "0 9 * * MON-FRI", Timezone: "America/New_York"}
	proto := schedule.ToProto()
	if proto.GetCronExpression() != schedule.CronExpression || proto.GetTimezone() != schedule.Timezone {
		t.Fatalf("ToProto() = %v, want %v", proto, schedule)
	}
	if got := ScheduleFromProto(proto); got != schedule {
		t.Fatalf("ScheduleFromProto() = %v, want %v", got, schedule)
	}
	if got := ScheduleFromProto(nil); got != (Schedule{}) {
		t.Fatalf("ScheduleFromProto(nil) = %v, want zero Schedule", got)
	}
	// The nested schedule is carried on workflow responses, not flat.
	response := (&GetWorkflowResponse{Schedule: schedule}).ToProto()
	if response.GetSchedule().GetCronExpression() != schedule.CronExpression ||
		response.GetSchedule().GetTimezone() != schedule.Timezone {
		t.Fatalf("GetWorkflowResponse schedule = %v, want %v", response.GetSchedule(), schedule)
	}
}

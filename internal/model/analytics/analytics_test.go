package analytics_test

import (
	"testing"

	"google.golang.org/protobuf/proto"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	analyticspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/analytics"
)

func TestGetUserAnalyticsResponseToProto(t *testing.T) {
	response := (&analyticsmodel.GetUserAnalyticsResponse{
		TotalWorkflows:              19,
		TotalJobs:                   286,
		TotalJoblogs:                26056,
		TotalJobExecutionDurationMs: 5225,
		TotalLoggedJobs:             200,
		TotalTerminalDurationMs:     4000,
		TotalTerminalLogs:           20000,
		WorkflowKinds: []*analyticsmodel.WorkflowKindAnalytics{
			{
				Kind:                        "CONTAINER",
				TotalWorkflows:              17,
				TotalJobs:                   219,
				TotalJoblogs:                26056,
				TotalJobExecutionDurationMs: 5222,
				TotalLoggedJobs:             150,
				TotalTerminalDurationMs:     3000,
				TotalTerminalLogs:           15000,
			},
		},
		TopWorkflows: []*analyticsmodel.WorkflowAnalyticsSummary{
			{
				WorkflowID:                  "workflow-1",
				WorkflowName:                "daily-report",
				Kind:                        "CONTAINER",
				TotalJobs:                   42,
				TotalJoblogs:                1200,
				TotalJobExecutionDurationMs: 900,
				TotalLoggedJobs:             30,
				TotalTerminalDurationMs:     700,
				TotalTerminalLogs:           900,
			},
		},
	}).ToProto()

	want := &analyticspb.GetUserAnalyticsResponse{
		TotalWorkflows: 19, TotalJobs: 286, TotalJoblogs: 26056, TotalJobExecutionDurationMs: 5225, TotalLoggedJobs: 200, TotalTerminalDurationMs: 4000, TotalTerminalLogs: 20000,
		WorkflowKinds: []*analyticspb.WorkflowKindAnalytics{{
			Kind: "CONTAINER", TotalWorkflows: 17, TotalJobs: 219, TotalJoblogs: 26056, TotalJobExecutionDurationMs: 5222, TotalLoggedJobs: 150, TotalTerminalDurationMs: 3000, TotalTerminalLogs: 15000,
		}},
		TopWorkflows: []*analyticspb.WorkflowAnalyticsSummary{{
			WorkflowId: "workflow-1", WorkflowName: "daily-report", Kind: "CONTAINER",
			TotalJobs: 42, TotalJoblogs: 1200, TotalJobExecutionDurationMs: 900, TotalLoggedJobs: 30, TotalTerminalDurationMs: 700, TotalTerminalLogs: 900,
		}},
	}
	if !proto.Equal(response, want) {
		t.Fatalf("ToProto = %v, want %v", response, want)
	}
}

func TestGetWorkflowAnalyticsResponseToProto(t *testing.T) {
	response := (&analyticsmodel.GetWorkflowAnalyticsResponse{
		WorkflowID:                  "workflow-1",
		TotalJobExecutionDurationMs: 61000,
		TotalJobs:                   1,
		TotalJoblogs:                101,
		TotalLoggedJobs:             1,
		TotalTerminalDurationMs:     1000,
		TotalTerminalLogs:           1,
	}).ToProto()

	want := &analyticspb.GetWorkflowAnalyticsResponse{
		WorkflowId: "workflow-1", TotalJobExecutionDurationMs: 61000, TotalJobs: 1, TotalJoblogs: 101,
		TotalLoggedJobs: 1, TotalTerminalDurationMs: 1000, TotalTerminalLogs: 1,
	}
	if !proto.Equal(response, want) {
		t.Fatalf("ToProto = %v, want %v", response, want)
	}
}

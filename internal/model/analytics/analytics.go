package analytics

import (
	analyticspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/analytics"
)

// GetUserAnalyticsResponse represents the response for user analytics.
type GetUserAnalyticsResponse struct {
	TotalWorkflows              uint32                      `db:"total_workflows"`
	TotalJobs                   uint64                      `db:"total_jobs"`
	TotalJoblogs                uint64                      `db:"total_joblogs"`
	TotalJobExecutionDurationMs uint64                      `db:"total_job_execution_duration_ms"`
	TotalLoggedJobs             uint64                      `db:"total_logged_jobs"`
	TotalTerminalDurationMs     uint64                      `db:"total_terminal_duration_ms"`
	TotalTerminalLogs           uint64                      `db:"total_terminal_logs"`
	WorkflowKinds               []*WorkflowKindAnalytics    `db:"-"`
	TopWorkflows                []*WorkflowAnalyticsSummary `db:"-"`
}

// WorkflowKindAnalytics represents durable analytics grouped by workflow kind.
type WorkflowKindAnalytics struct {
	Kind                        string `db:"kind"`
	TotalWorkflows              uint32 `db:"total_workflows"`
	TotalJobs                   uint64 `db:"total_jobs"`
	TotalJoblogs                uint64 `db:"total_joblogs"`
	TotalJobExecutionDurationMs uint64 `db:"total_job_execution_duration_ms"`
	TotalLoggedJobs             uint64 `db:"total_logged_jobs"`
	TotalTerminalDurationMs     uint64 `db:"total_terminal_duration_ms"`
	TotalTerminalLogs           uint64 `db:"total_terminal_logs"`
}

// WorkflowAnalyticsSummary represents durable analytics for a single workflow.
type WorkflowAnalyticsSummary struct {
	WorkflowID                  string `db:"workflow_id"`
	WorkflowName                string `db:"workflow_name"`
	Kind                        string `db:"kind"`
	TotalJobs                   uint64 `db:"total_jobs"`
	TotalJoblogs                uint64 `db:"total_joblogs"`
	TotalJobExecutionDurationMs uint64 `db:"total_job_execution_duration_ms"`
	TotalLoggedJobs             uint64 `db:"total_logged_jobs"`
	TotalTerminalDurationMs     uint64 `db:"total_terminal_duration_ms"`
	TotalTerminalLogs           uint64 `db:"total_terminal_logs"`
}

// ToProto converts GetUserAnalyticsResponse to its protobuf representation.
func (r *GetUserAnalyticsResponse) ToProto() *analyticspb.GetUserAnalyticsResponse {
	workflowKinds := make([]*analyticspb.WorkflowKindAnalytics, 0, len(r.WorkflowKinds))
	for _, item := range r.WorkflowKinds {
		workflowKinds = append(workflowKinds, &analyticspb.WorkflowKindAnalytics{
			Kind:                        item.Kind,
			TotalWorkflows:              item.TotalWorkflows,
			TotalJobs:                   item.TotalJobs,
			TotalJoblogs:                item.TotalJoblogs,
			TotalJobExecutionDurationMs: item.TotalJobExecutionDurationMs,
			TotalLoggedJobs:             item.TotalLoggedJobs,
			TotalTerminalDurationMs:     item.TotalTerminalDurationMs,
			TotalTerminalLogs:           item.TotalTerminalLogs,
		})
	}

	topWorkflows := make([]*analyticspb.WorkflowAnalyticsSummary, 0, len(r.TopWorkflows))
	for _, item := range r.TopWorkflows {
		topWorkflows = append(topWorkflows, &analyticspb.WorkflowAnalyticsSummary{
			WorkflowId:                  item.WorkflowID,
			WorkflowName:                item.WorkflowName,
			Kind:                        item.Kind,
			TotalJobs:                   item.TotalJobs,
			TotalJoblogs:                item.TotalJoblogs,
			TotalJobExecutionDurationMs: item.TotalJobExecutionDurationMs,
			TotalLoggedJobs:             item.TotalLoggedJobs,
			TotalTerminalDurationMs:     item.TotalTerminalDurationMs,
			TotalTerminalLogs:           item.TotalTerminalLogs,
		})
	}

	return &analyticspb.GetUserAnalyticsResponse{
		TotalWorkflows:              r.TotalWorkflows,
		TotalJobs:                   r.TotalJobs,
		TotalJoblogs:                r.TotalJoblogs,
		TotalJobExecutionDurationMs: r.TotalJobExecutionDurationMs,
		TotalLoggedJobs:             r.TotalLoggedJobs,
		TotalTerminalDurationMs:     r.TotalTerminalDurationMs,
		TotalTerminalLogs:           r.TotalTerminalLogs,
		WorkflowKinds:               workflowKinds,
		TopWorkflows:                topWorkflows,
	}
}

// GetWorkflowAnalyticsResponse represents the response for workflow analytics.
type GetWorkflowAnalyticsResponse struct {
	WorkflowID                  string `db:"workflow_id"`
	TotalJobExecutionDurationMs uint64 `db:"total_job_execution_duration_ms"`
	TotalJobs                   uint64 `db:"total_jobs"`
	TotalJoblogs                uint64 `db:"total_joblogs"`
	TotalLoggedJobs             uint64 `db:"total_logged_jobs"`
	TotalTerminalDurationMs     uint64 `db:"total_terminal_duration_ms"`
	TotalTerminalLogs           uint64 `db:"total_terminal_logs"`
}

// ToProto converts GetWorkflowAnalyticsResponse to its protobuf representation.
func (r *GetWorkflowAnalyticsResponse) ToProto() *analyticspb.GetWorkflowAnalyticsResponse {
	return &analyticspb.GetWorkflowAnalyticsResponse{
		WorkflowId:                  r.WorkflowID,
		TotalJobExecutionDurationMs: r.TotalJobExecutionDurationMs,
		TotalJobs:                   r.TotalJobs,
		TotalJoblogs:                r.TotalJoblogs,
		TotalLoggedJobs:             r.TotalLoggedJobs,
		TotalTerminalDurationMs:     r.TotalTerminalDurationMs,
		TotalTerminalLogs:           r.TotalTerminalLogs,
	}
}

package server

import analyticspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/analytics"

type userAnalyticsHTTPResponse struct {
	TotalWorkflows              uint32                                 `json:"total_workflows"`
	TotalJobs                   uint64                                 `json:"total_jobs"`
	TotalJoblogs                uint64                                 `json:"total_joblogs"`
	TotalJobExecutionDurationMs uint64                                 `json:"total_job_execution_duration_ms"`
	TotalLoggedJobs             uint64                                 `json:"total_logged_jobs"`
	TotalTerminalDurationMs     uint64                                 `json:"total_terminal_duration_ms"`
	TotalTerminalLogs           uint64                                 `json:"total_terminal_logs"`
	WorkflowKinds               []workflowKindAnalyticsHTTPResponse    `json:"workflow_kinds"`
	TopWorkflows                []workflowAnalyticsSummaryHTTPResponse `json:"top_workflows"`
}

type workflowKindAnalyticsHTTPResponse struct {
	Kind                        string `json:"kind"`
	TotalWorkflows              uint32 `json:"total_workflows"`
	TotalJobs                   uint64 `json:"total_jobs"`
	TotalJoblogs                uint64 `json:"total_joblogs"`
	TotalJobExecutionDurationMs uint64 `json:"total_job_execution_duration_ms"`
	TotalLoggedJobs             uint64 `json:"total_logged_jobs"`
	TotalTerminalDurationMs     uint64 `json:"total_terminal_duration_ms"`
	TotalTerminalLogs           uint64 `json:"total_terminal_logs"`
}

type workflowAnalyticsSummaryHTTPResponse struct {
	WorkflowID                  string `json:"workflow_id"`
	WorkflowName                string `json:"workflow_name"`
	Kind                        string `json:"kind"`
	TotalJobs                   uint64 `json:"total_jobs"`
	TotalJoblogs                uint64 `json:"total_joblogs"`
	TotalJobExecutionDurationMs uint64 `json:"total_job_execution_duration_ms"`
	TotalLoggedJobs             uint64 `json:"total_logged_jobs"`
	TotalTerminalDurationMs     uint64 `json:"total_terminal_duration_ms"`
	TotalTerminalLogs           uint64 `json:"total_terminal_logs"`
}

type workflowAnalyticsHTTPResponse struct {
	WorkflowID                  string `json:"workflow_id"`
	TotalJobExecutionDurationMs uint64 `json:"total_job_execution_duration_ms"`
	TotalJobs                   uint64 `json:"total_jobs"`
	TotalJoblogs                uint64 `json:"total_joblogs"`
	TotalLoggedJobs             uint64 `json:"total_logged_jobs"`
	TotalTerminalDurationMs     uint64 `json:"total_terminal_duration_ms"`
	TotalTerminalLogs           uint64 `json:"total_terminal_logs"`
}

func newUserAnalyticsHTTPResponse(res *analyticspb.GetUserAnalyticsResponse) userAnalyticsHTTPResponse {
	workflowKinds := make([]workflowKindAnalyticsHTTPResponse, 0, len(res.GetWorkflowKinds()))
	for _, item := range res.GetWorkflowKinds() {
		workflowKinds = append(workflowKinds, workflowKindAnalyticsHTTPResponse{
			Kind:                        item.GetKind(),
			TotalWorkflows:              item.GetTotalWorkflows(),
			TotalJobs:                   item.GetTotalJobs(),
			TotalJoblogs:                item.GetTotalJoblogs(),
			TotalJobExecutionDurationMs: item.GetTotalJobExecutionDurationMs(),
			TotalLoggedJobs:             item.GetTotalLoggedJobs(),
			TotalTerminalDurationMs:     item.GetTotalTerminalDurationMs(),
			TotalTerminalLogs:           item.GetTotalTerminalLogs(),
		})
	}

	topWorkflows := make([]workflowAnalyticsSummaryHTTPResponse, 0, len(res.GetTopWorkflows()))
	for _, item := range res.GetTopWorkflows() {
		topWorkflows = append(topWorkflows, workflowAnalyticsSummaryHTTPResponse{
			WorkflowID:                  item.GetWorkflowId(),
			WorkflowName:                item.GetWorkflowName(),
			Kind:                        item.GetKind(),
			TotalJobs:                   item.GetTotalJobs(),
			TotalJoblogs:                item.GetTotalJoblogs(),
			TotalJobExecutionDurationMs: item.GetTotalJobExecutionDurationMs(),
			TotalLoggedJobs:             item.GetTotalLoggedJobs(),
			TotalTerminalDurationMs:     item.GetTotalTerminalDurationMs(),
			TotalTerminalLogs:           item.GetTotalTerminalLogs(),
		})
	}

	return userAnalyticsHTTPResponse{
		TotalWorkflows:              res.GetTotalWorkflows(),
		TotalJobs:                   res.GetTotalJobs(),
		TotalJoblogs:                res.GetTotalJoblogs(),
		TotalJobExecutionDurationMs: res.GetTotalJobExecutionDurationMs(),
		TotalLoggedJobs:             res.GetTotalLoggedJobs(),
		TotalTerminalDurationMs:     res.GetTotalTerminalDurationMs(),
		TotalTerminalLogs:           res.GetTotalTerminalLogs(),
		WorkflowKinds:               workflowKinds,
		TopWorkflows:                topWorkflows,
	}
}

func newWorkflowAnalyticsHTTPResponse(res *analyticspb.GetWorkflowAnalyticsResponse) workflowAnalyticsHTTPResponse {
	return workflowAnalyticsHTTPResponse{
		WorkflowID:                  res.GetWorkflowId(),
		TotalJobExecutionDurationMs: res.GetTotalJobExecutionDurationMs(),
		TotalJobs:                   res.GetTotalJobs(),
		TotalJoblogs:                res.GetTotalJoblogs(),
		TotalLoggedJobs:             res.GetTotalLoggedJobs(),
		TotalTerminalDurationMs:     res.GetTotalTerminalDurationMs(),
		TotalTerminalLogs:           res.GetTotalTerminalLogs(),
	}
}

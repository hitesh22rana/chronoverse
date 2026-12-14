export type WorkflowAnalytics = {
    workflow_id: string
    total_job_execution_duration_ms: number
    total_jobs: number
    total_joblogs: number
    total_logged_jobs: number
    total_terminal_duration_ms: number
    total_terminal_logs: number
}

export type WorkflowKindAnalytics = {
    kind: string
    total_workflows: number
    total_jobs: number
    total_joblogs: number
    total_job_execution_duration_ms: number
    total_logged_jobs: number
    total_terminal_duration_ms: number
    total_terminal_logs: number
}

export type WorkflowAnalyticsSummary = {
    workflow_id: string
    workflow_name: string
    kind: string
    total_jobs: number
    total_joblogs: number
    total_job_execution_duration_ms: number
    total_logged_jobs: number
    total_terminal_duration_ms: number
    total_terminal_logs: number
}

export type UserAnalytics = {
    total_workflows: number
    total_jobs: number
    total_joblogs: number
    total_job_execution_duration_ms: number
    total_logged_jobs: number
    total_terminal_duration_ms: number
    total_terminal_logs: number
    workflow_kinds: WorkflowKindAnalytics[]
    top_workflows: WorkflowAnalyticsSummary[]
}

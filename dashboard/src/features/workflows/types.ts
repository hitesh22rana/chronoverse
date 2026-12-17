export type Workflow = {
    id: string
    name: string
    kind: string
    payload: string
    build_status: string
    cron_expression: string
    timezone: string
    consecutive_job_failures_count?: number
    max_consecutive_job_failures_allowed: number
    log_retention: boolean
    created_at: string
    updated_at: string
    terminated_at?: string
}

export type WorkflowsResponse = {
    workflows: Workflow[]
    cursor?: string
}

export type CreateWorkflowPayload = {
    name: string
    kind: string
    payload: string
    cron_expression: string
    timezone: string
    max_consecutive_job_failures_allowed: number
    log_retention: boolean
}

export type UpdateWorkflowDetails = {
    name: string
    payload: string
    cron_expression: string
    timezone: string
    max_consecutive_job_failures_allowed: number
}

/**
 * The API omits empty fields, so a stored workflow can arrive without
 * cron_expression or timezone (empty timezone means UTC). Normalize at the
 * API boundary so list/detail rendering can rely on both being strings.
 */
export function normalizeWorkflow(workflow: Workflow): Workflow {
    return {
        ...workflow,
        cron_expression: workflow.cron_expression ?? "",
        timezone: workflow.timezone || "UTC",
    }
}

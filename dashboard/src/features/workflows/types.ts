/** A workflow's automatic schedule, nested on every workflow contract. */
export type WorkflowSchedule = {
    cron_expression: string
    timezone: string
}

export type Workflow = {
    id: string
    name: string
    kind: string
    payload: string
    build_status: string
    schedule: WorkflowSchedule
    consecutive_job_failures_count?: number
    max_consecutive_job_failures_allowed: number
    log_retention: boolean
    created_at: string
    updated_at: string
    terminated_at?: string
    /**
     * Optimistic-concurrency revision of the editable configuration.
     * Starts at 1 and bumps when the configuration canonically
     * changes and when the workflow is terminated, so a stale editor
     * cannot silently reactivate it: build completion, failure counts
     * and pure respellings leave it unchanged. Pass it back as
     * `expected_config_revision` on update.
     */
    config_revision: number
    /**
     * Server-recorded time automatic scheduling quiesced (no future
     * occurrence) for the current generation. Authoritative: present
     * only when the server actually stopped the chain. Absent/empty
     * when scheduling is live.
     */
    schedule_quiesced_at?: string
}

/**
 * Only a completed, non-terminated workflow actually runs on its
 * schedule; anything else has no future occurrence to preview or
 * claim, and no manual run to offer.
 */
export function isWorkflowRunnable(
    workflow: Pick<Workflow, "build_status" | "terminated_at"> | null | undefined,
): boolean {
    return workflow?.build_status === "COMPLETED" && !workflow?.terminated_at
}

export type WorkflowsResponse = {
    workflows: Workflow[]
    cursor?: string
}

export type CreateWorkflowPayload = {
    name: string
    kind: string
    payload: string
    schedule: WorkflowSchedule
    max_consecutive_job_failures_allowed: number
    log_retention: boolean
}

export type CreateWorkflowResponse = {
    id: string
    config_revision: number
}

export type UpdateWorkflowDetails = {
    name: string
    payload: string
    schedule: WorkflowSchedule
    max_consecutive_job_failures_allowed: number
    /**
     * Required. The `config_revision` loaded before editing. The server
     * refuses the update with 409 when the stored revision has moved,
     * so a stale editor cannot overwrite a newer configuration.
     */
    expected_config_revision: number
}

export type UpdateWorkflowResponse = {
    /** The `config_revision` after the update; adopt it for the next edit. */
    config_revision: number
}

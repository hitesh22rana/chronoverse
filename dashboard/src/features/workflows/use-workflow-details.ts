"use client"

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"

import { createIdempotencyKey, fetchApi, fetchApiJson } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
import { queryRefetchIntervals, queryStaleTimes } from "@/lib/api/query-policy"
import { queryKeys } from "@/lib/api/query-keys"
import type { WorkflowAnalytics } from "@/features/analytics/types"
import { refreshWorkflowEdit, useWorkflowScope, type WorkflowScope } from "./workflow-freshness"
import { useDeleteWorkflow } from "./use-delete-workflow"
import type { UpdateWorkflowDetails, UpdateWorkflowResponse, Workflow } from "@/features/workflows/types"

type UseWorkflowDetailsOptions = {
    analytics?: boolean
}

export type UpdateWorkflowCallbacks = {
    /** Receives the config_revision the update produced; adopt it for the next edit. */
    onSuccess?: (_configRevision: number) => void
    /**
     * Called instead of an error toast when the server refuses the save
     * with 409 because the expected config_revision is stale. The caller
     * owns the review-and-overwrite choice; nothing was applied.
     */
    onConflict?: (_error: Error) => void
}

function isConflict(error: Error) {
    return "status" in error && Number(error.status) === 409
}

// Several components can consume this hook at once (for example the job page
// and the logs viewer inside it). Keying toasts by error identity keeps one
// failed fetch to one toast no matter how many consumers render it.
const toastedWorkflowErrors = new WeakSet<Error>()

export function useWorkflowDetails(
    routeWorkflowId: string,
    { analytics = false }: UseWorkflowDetailsOptions = {},
) {
    const workflowId = routeWorkflowId.toLowerCase()
    const queryClient = useQueryClient()
    const scope = useWorkflowScope(workflowId)
    const detailKey = queryKeys.workflow.detail(workflowId)

    const getWorkflowQuery = useQuery<Workflow, Error>({
        queryKey: scope.queryKey(detailKey),
        queryFn: ({ signal }) => scope.read(detailKey, signal, async () =>
            fetchApiJson<Workflow>(apiEndpoints.workflows.detail(workflowId), "failed to fetch workflow details", { signal })),
        enabled: scope.readable,
        refetchInterval: (query) => {
            const workflow = query.state.data
            if (workflow?.build_status !== "QUEUED" && workflow?.build_status !== "STARTED") {
                return false
            }
            // A terminated workflow can only show an active build status on
            // rows written before termination settled the build: poll those
            // at the idle rate so the badge still resolves, never fast.
            return workflow?.terminated_at
                ? queryRefetchIntervals.idleWorkflowList
                : queryRefetchIntervals.activeWorkflowBuild
        },
        staleTime: queryStaleTimes.workflowDetails,
    })

    if (scope.available && getWorkflowQuery.error instanceof Error && !toastedWorkflowErrors.has(getWorkflowQuery.error)) {
        toastedWorkflowErrors.add(getWorkflowQuery.error)
        toast.error(getWorkflowQuery.error.message)
    }

    const updateWorkflowMutation = useMutation({
        mutationFn: async (command: {
            payload: UpdateWorkflowDetails
            idempotencyKey: string
            scope: WorkflowScope
            onConflict?: (_error: Error) => void
        }) => {
            const { scope } = command
            scope.requireCurrent()
            const response = await fetchApi(apiEndpoints.workflows.detail(scope.id), "failed to update workflow", {
                method: "PUT",
                signal: scope.signal(),
                headers: {
                    "Idempotency-Key": command.idempotencyKey,
                },
                body: JSON.stringify(command.payload),
            })
            const result = await response.json() as UpdateWorkflowResponse
            return result.config_revision
        },
        onSuccess: (configRevision, submitted) => {
            const scope = submitted.scope
            if (!scope.isCurrent()) return
            // Adopt the returned revision into the cached workflow before
            // refreshing, so a consecutive edit opened from this cache
            // expects the revision this save produced instead of
            // conflicting with itself if the refresh has not landed yet.
            queryClient.setQueryData<Workflow>(scope.queryKey(detailKey), (cached) =>
                cached ? { ...cached, config_revision: configRevision } : cached)
            void refreshWorkflowEdit(queryClient, scope.id, true, scope.isCurrent)
            toast.success("Workflow updated")
        },
        onError: (error, submitted) => {
            const scope = submitted.scope
            if (!scope.isCurrent()) return
            // A stale-revision 409 applied nothing and is the caller's
            // explicit overwrite/reload choice, not a generic failure.
            if (isConflict(error) && submitted.onConflict) {
                submitted.onConflict(error)
                return
            }
            toast.error(error.message)
        }
    })

    const terminateWorkflowMutation = useMutation({
        mutationFn: async (scope: WorkflowScope) => {
            scope.requireCurrent()
            await fetchApi(apiEndpoints.workflows.detail(scope.id), "failed to terminate workflow", {
                method: "PATCH",
                signal: scope.signal(),
            })
        },
        onSuccess: (_, scope) => {
            if (!scope.isCurrent()) return
            void refreshWorkflowEdit(queryClient, scope.id, false, scope.isCurrent)
            toast.success("Workflow terminated")
        },
        onError: (error, scope) => {
            if (scope.isCurrent()) toast.error(error.message)
        }
    })

    const deletion = useDeleteWorkflow(scope)

    const getWorkflowAnalyticsQuery = useQuery<WorkflowAnalytics, Error>({
        queryKey: scope.queryKey(queryKeys.workflow.analytics(workflowId)),
        queryFn: async ({ signal }) => {
            scope.requireCurrent()
            return fetchApiJson<WorkflowAnalytics>(
                apiEndpoints.analytics.workflow(workflowId), "failed to fetch workflow analytics", { signal },
            )
        },
        enabled: analytics && scope.available,
        staleTime: queryStaleTimes.analytics,
        refetchOnWindowFocus: false,
    })

    return {
        workflow: (scope.available ? getWorkflowQuery.data : undefined) as Workflow,
        isWorkflowAvailable: scope.available,
        isLoading: getWorkflowQuery.isLoading,
        fetchStatus: getWorkflowQuery.fetchStatus,
        error: getWorkflowQuery.error,
        refetch: () => scope.canRead() ? getWorkflowQuery.refetch() : undefined,
        // Every call is a new intent with a fresh idempotency key: an
        // explicit overwrite after a 409 must not replay under the key
        // of the refused attempt.
        updateWorkflow: (payload: UpdateWorkflowDetails, callbacks?: UpdateWorkflowCallbacks) => updateWorkflowMutation.mutate({
            payload,
            scope,
            idempotencyKey: createIdempotencyKey(),
            onConflict: callbacks?.onConflict,
        }, {
            onSuccess: (configRevision) => { if (scope.isCurrent()) callbacks?.onSuccess?.(configRevision) },
        }),
        isUpdating: updateWorkflowMutation.isPending,
        updateError: updateWorkflowMutation.error,
        terminateWorkflow: () => terminateWorkflowMutation.mutate(scope),
        isTerminating: terminateWorkflowMutation.isPending,
        terminateError: terminateWorkflowMutation.error,
        ...deletion,
        workflowAnalytics: scope.available ? getWorkflowAnalyticsQuery.data : undefined,
        isAnalyticsLoading: getWorkflowAnalyticsQuery.isLoading,
        isAnalyticsFetching: getWorkflowAnalyticsQuery.isFetching,
        analyticsError: getWorkflowAnalyticsQuery.error,
        refetchAnalytics: () => scope.isCurrent() ? getWorkflowAnalyticsQuery.refetch() : undefined,
    }
}

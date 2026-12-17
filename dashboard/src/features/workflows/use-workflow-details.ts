"use client"

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"

import { createIdempotencyKey, fetchApi, fetchApiJson } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
import { queryRefetchIntervals, queryStaleTimes } from "@/lib/api/query-policy"
import { queryKeys } from "@/lib/api/query-keys"
import type { WorkflowAnalytics } from "@/features/analytics/types"
import {
    normalizeWorkflowAnalytics,
    type WorkflowAnalyticsPayload,
} from "@/features/analytics/analytics-data"
import { refreshWorkflowEdit, useWorkflowScope, type WorkflowScope } from "./workflow-freshness"
import { useDeleteWorkflow } from "./use-delete-workflow"
import { normalizeWorkflow, type UpdateWorkflowDetails, type Workflow } from "@/features/workflows/types"

type UseWorkflowDetailsOptions = {
    analytics?: boolean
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
            normalizeWorkflow(await fetchApiJson<Workflow>(apiEndpoints.workflows.detail(workflowId), "failed to fetch workflow details", { signal }))),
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
        mutationFn: async (command: { payload: UpdateWorkflowDetails; idempotencyKey: string; scope: WorkflowScope }) => {
            const { scope } = command
            scope.requireCurrent()
            await fetchApi(apiEndpoints.workflows.detail(scope.id), "failed to update workflow", {
                method: "PUT",
                signal: scope.signal(),
                headers: {
                    "Idempotency-Key": command.idempotencyKey,
                },
                body: JSON.stringify(command.payload),
            })
        },
        onSuccess: (_, submitted) => {
            const scope = submitted.scope
            if (!scope.isCurrent()) return
            void refreshWorkflowEdit(queryClient, scope.id, true, scope.isCurrent)
            toast.success("Workflow updated")
        },
        onError: (error, submitted) => {
            const scope = submitted.scope
            if (scope.isCurrent()) toast.error(error.message)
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
            return normalizeWorkflowAnalytics(await fetchApiJson<WorkflowAnalyticsPayload>(
                apiEndpoints.analytics.workflow(workflowId), "failed to fetch workflow analytics", { signal },
            ), workflowId)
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
        updateWorkflow: (payload: UpdateWorkflowDetails, onSuccess?: () => void) => updateWorkflowMutation.mutate({
            payload,
            scope,
            idempotencyKey: createIdempotencyKey(),
        }, { onSuccess: () => { if (scope.isCurrent()) onSuccess?.() } }),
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

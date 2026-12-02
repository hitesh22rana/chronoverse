"use client"

import { useIsMutating, useMutation, useQueryClient } from "@tanstack/react-query"
import { useRouter } from "next/navigation"
import { toast } from "sonner"

import { fetchApi } from "@/lib/api/client"
import { apiEndpoints } from "@/lib/api/endpoints"
import { queryKeys } from "@/lib/api/query-keys"
import { workflowIdFromPath } from "@/lib/workflow-route"

import { refreshQueries, workflowDescendants, type WorkflowScope } from "./workflow-freshness"

function statusOf(error: unknown) {
    return error instanceof Error && "status" in error ? Number(error.status) : undefined
}

async function requestWithinDeleteBudget(signal: AbortSignal, request: (_signal: AbortSignal) => Promise<Response>) {
    const controller = new AbortController()
    const abort = () => controller.abort(signal.reason)
    signal.addEventListener("abort", abort, { once: true })
    const timeout = setTimeout(() => controller.abort(new DOMException("Request timed out", "TimeoutError")), 10_000)
    try {
        return await request(controller.signal)
    } finally {
        clearTimeout(timeout)
        signal.removeEventListener("abort", abort)
    }
}

async function checkWorkflowAfterDelete(url: string, signal: AbortSignal) {
    try {
        await requestWithinDeleteBudget(signal, (signal) => fetchApi(url, "failed to verify workflow", { signal }))
        return "available"
    } catch (error) {
        const status = statusOf(error)
        // The scoped GET also returns 404 for workflows owned by another account.
        if (status === 401 || status === 403 || status === 404) return "unavailable"
        return "unknown"
    }
}

export function useDeleteWorkflow(scope: WorkflowScope) {
    const router = useRouter()
    const queryClient = useQueryClient()

    function discardWorkflowReads(scope: WorkflowScope, deleted: boolean) {
        scope.retire(deleted)
        const filters = workflowDescendants(scope.id)
        const cancel = queryClient.cancelQueries(filters)
        void cancel.then(() => { if (scope.isSessionCurrent()) queryClient.removeQueries(filters) })
        if (workflowIdFromPath(window.location.pathname) === scope.id) router.replace("/")
        void refreshQueries(queryClient, { predicate: ({ queryKey: [family] }) =>
            family === queryKeys.workflows.all[0] || family === queryKeys.userAnalytics[0] }, scope.isSessionCurrent)
    }

    const mutationKey = ["delete-workflow", scope.sessionGeneration, scope.id]
    const pending = { mutationKey, exact: true }
    const isDeleting = useIsMutating(pending) > 0
    const mutation = useMutation({
        mutationKey,
        networkMode: "always",
        retry: false,
        mutationFn: async (scope: WorkflowScope) => {
            scope.requireCurrent()
            await requestWithinDeleteBudget(scope.signal(), (signal) =>
                fetchApi(apiEndpoints.workflows.detail(scope.id), "failed to delete workflow", { method: "DELETE", signal }),
            )
        },
        onSuccess: (_, scope) => {
            if (!scope.isCurrent()) return
            discardWorkflowReads(scope, true)
            toast.success("workflow deleted successfully")
        },
        onError: async (error, scope) => {
            if (!scope.isCurrent()) return
            const status = statusOf(error)
            // DELETE can return 404 if a concurrent edit reactivated the workflow.
            if (!shouldVerifyDeletion(error, status)) {
                toast.error(error.message)
                return
            }
            const outcome = await checkWorkflowAfterDelete(apiEndpoints.workflows.detail(scope.id), scope.signal())
            if (!scope.isCurrent()) return
            if (outcome === "unavailable") {
                discardWorkflowReads(scope, false)
                toast.error("Could not confirm deletion because the workflow is unavailable.")
                return
            }
            if (outcome === "available") {
                void refreshQueries(queryClient, { queryKey: queryKeys.workflow.detail(scope.id), exact: true }, scope.isCurrent)
            }
            toast.error(outcome === "available"
                ? "The workflow was still present when checked. The delete outcome is unconfirmed."
                : "Could not confirm whether the workflow was deleted")
        },
    })
    return {
        deleteWorkflow: () => {
            if (!queryClient.isMutating(pending)) mutation.mutate(scope)
        },
        isDeleting,
        deleteError: mutation.error,
    }
}

function shouldVerifyDeletion(error: Error, status: number | undefined) {
    return error instanceof TypeError || error.name === "TimeoutError" || status === 401 || status === 403 || status === 404 ||
        status === 408 || (status !== undefined && status >= 500)
}
